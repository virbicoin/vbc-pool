package payouts

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/util"
)

// The payer tests keep their data in the Redis the storage tests use (`make redis-start`),
// under their own prefix: the two packages are tested at the same time and the storage tests
// delete every key of theirs.
const (
	testRedis  = "127.0.0.1:6379"
	testPrefix = "payertest"
)

const (
	poolAddress = "0x00000000000000000000000000000000000000aa"
	minerA      = "0x1111111111111111111111111111111111111111"
	minerB      = "0x2222222222222222222222222222222222222222"
	zeroAddress = "0x0000000000000000000000000000000000000000"

	oneCoin   = int64(1000000000) // in Shannon
	threshold = int64(500000000)
)

// fakeNode is the node the payer talks to. It holds the pool account, takes the payout
// transactions and mines them, or not.
type fakeNode struct {
	sync.Mutex
	peers        int64
	locked       bool     // the pool account cannot sign
	balance      *big.Int // of the pool account, in Wei
	balanceError string   // eth_getBalance fails with this message
	sendError    string   // eth_sendTransaction fails with this message
	zeroHash     bool     // eth_sendTransaction answers the zero hash, as Parity does when it cannot send
	mine         bool     // a sent tx gets a receipt
	mineAfter    int      // lookups answered "not mined yet" before the receipt appears
	status       string   // status of the receipts, 0x1 if empty
	dropped      bool     // the node no longer knows the txs it took (eth_getTransactionByHash answers null)
	lookupError  string   // eth_getTransactionReceipt and eth_getTransactionByHash fail with this message
	sent         []map[string]string
	calls        map[string]int
	lookups      map[string]int
}

func newFakeNode() *fakeNode {
	return &fakeNode{
		peers:   5,
		balance: new(big.Int).Mul(big.NewInt(1000), util.Ether),
		mine:    true,
		calls:   map[string]int{},
		lookups: map[string]int{},
	}
}

func (n *fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	n.Lock()
	defer n.Unlock()
	n.calls[req.Method]++

	reply := map[string]interface{}{"jsonrpc": "2.0", "id": 0}
	fail := func(message string) {
		reply["error"] = map[string]interface{}{"code": -32000, "message": message}
	}
	switch req.Method {
	case "net_peerCount":
		reply["result"] = fmt.Sprintf("0x%x", n.peers)
	case "eth_sign":
		if n.locked {
			fail("authentication needed: password or unlock")
			break
		}
		reply["result"] = "0x" + strings.Repeat("ab", 65)
	case "eth_getBalance":
		if n.balanceError != "" {
			fail(n.balanceError)
			break
		}
		reply["result"] = "0x" + n.balance.Text(16)
	case "eth_sendTransaction":
		if n.sendError != "" {
			fail(n.sendError)
			break
		}
		if n.zeroHash {
			reply["result"] = "0x" + strings.Repeat("0", 64)
			break
		}
		var params []map[string]string
		json.Unmarshal(req.Params, &params)
		n.sent = append(n.sent, params[0])
		reply["result"] = fmt.Sprintf("0x%064x", len(n.sent))
	case "eth_getTransactionByHash":
		if n.lookupError != "" {
			fail(n.lookupError)
			break
		}
		var params []string
		json.Unmarshal(req.Params, &params)
		reply["result"] = nil
		for i := range n.sent {
			if fmt.Sprintf("0x%064x", i+1) != params[0] || n.dropped {
				continue
			}
			tx := map[string]interface{}{"hash": params[0], "blockHash": nil} // waits to be mined
			if n.mine {
				tx["blockHash"] = "0x" + strings.Repeat("cd", 32)
			}
			reply["result"] = tx
		}
	case "eth_getTransactionReceipt":
		if n.lookupError != "" {
			fail(n.lookupError)
			break
		}
		var params []string
		json.Unmarshal(req.Params, &params)
		n.lookups[params[0]]++
		reply["result"] = nil
		if n.mine && n.lookups[params[0]] > n.mineAfter {
			status := n.status
			if status == "" {
				status = "0x1"
			}
			reply["result"] = map[string]string{
				"transactionHash": params[0],
				"blockHash":       "0x" + strings.Repeat("cd", 32),
				"gasUsed":         "0x5208",
				"status":          status,
			}
		}
	default:
		fail("the method " + req.Method + " does not exist")
	}
	json.NewEncoder(w).Encode(reply)
}

func (n *fakeNode) set(change func(n *fakeNode)) {
	n.Lock()
	defer n.Unlock()
	change(n)
}

// transactions lists the transactions the node took, in order.
func (n *fakeNode) transactions() []map[string]string {
	n.Lock()
	defer n.Unlock()
	return append([]map[string]string(nil), n.sent...)
}

// paidTo lists the receivers of those transactions.
func (n *fakeNode) paidTo() []string {
	var to []string
	for _, tx := range n.transactions() {
		to = append(to, tx["to"])
	}
	return to
}

// receiptLookups tells how many times the receipt of a tx was asked for.
func (n *fakeNode) receiptLookups(txHash string) int {
	n.Lock()
	defer n.Unlock()
	return n.lookups[txHash]
}

func (n *fakeNode) count(method string) int {
	n.Lock()
	defer n.Unlock()
	return n.calls[method]
}

func (n *fakeNode) totalCalls() int {
	n.Lock()
	defer n.Unlock()
	total := 0
	for _, c := range n.calls {
		total += c
	}
	return total
}

func testBackend(t *testing.T) *storage.RedisClient {
	t.Helper()
	backend := storage.NewRedisClient(&storage.Config{Endpoint: testRedis}, testPrefix)
	if _, err := backend.Check(); err != nil {
		t.Fatalf("Redis is not reachable at %s (start it with `make redis-start`): %v", testRedis, err)
	}
	clean := func() {
		for _, key := range backend.Client().Keys(context.Background(), testPrefix+":*").Val() {
			backend.Client().Del(context.Background(), key)
		}
	}
	clean()
	t.Cleanup(func() {
		clean()
		backend.Client().Close()
	})
	return backend
}

func testProcessor(t *testing.T, node *fakeNode, backend *storage.RedisClient) *PayoutsProcessor {
	t.Helper()
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	u := NewPayoutsProcessor(&PayoutsConfig{
		RequirePeers: 2,
		Daemon:       server.URL,
		Timeout:      "2s",
		Address:      poolAddress,
		Gas:          "21000",
		GasPrice:     "50000000000",
		AutoGas:      true,
		Threshold:    threshold,
	}, backend)
	u.receiptCheckInterval = time.Millisecond
	u.receiptTimeout = 5 * time.Second
	return u
}

// runRound runs one payout round and fails the test if it does not come back.
func runRound(t *testing.T, u *PayoutsProcessor) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		u.process()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the payout round did not return")
	}
}

func credit(t *testing.T, backend *storage.RedisClient, login string, shannon int64) {
	t.Helper()
	if err := backend.Client().HSet(context.Background(), testPrefix+":miners:"+login, "balance", strconv.FormatInt(shannon, 10)).Err(); err != nil {
		t.Fatalf("Failed to credit %s: %v", login, err)
	}
}

// account reads a miner's balance, pending and paid amounts, "" for a field that was never written.
func account(backend *storage.RedisClient, login string) (balance, pending, paid string) {
	fields := backend.Client().HGetAll(context.Background(), testPrefix+":miners:"+login).Val()
	return fields["balance"], fields["pending"], fields["paid"]
}

func members(backend *storage.RedisClient, key string) []string {
	return backend.Client().ZRange(context.Background(), testPrefix+":"+key, 0, -1).Val()
}

func lock(backend *storage.RedisClient) string {
	return backend.Client().Get(context.Background(), testPrefix+":payments:lock").Val()
}

func expectAccount(t *testing.T, backend *storage.RedisClient, login, balance, pending, paid string) {
	t.Helper()
	b, pe, pa := account(backend, login)
	if b != balance || pe != pending || pa != paid {
		t.Errorf("%s has balance %q, pending %q, paid %q, want %q, %q, %q", login, b, pe, pa, balance, pending, paid)
	}
}

// expectNothingToResolve checks that no payment is locked or half-done in the backend.
func expectNothingToResolve(t *testing.T, backend *storage.RedisClient) {
	t.Helper()
	if v := lock(backend); v != "" {
		t.Errorf("payouts are locked by %q", v)
	}
	if pending := members(backend, "payments:pending"); len(pending) != 0 {
		t.Errorf("pending payments %v, want none", pending)
	}
}

func TestProcessPaysThePayeesOverTheThreshold(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.mineAfter = 3
	u := testProcessor(t, node, backend)
	u.config.AutoGas = false

	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, threshold) // the threshold itself is not over it
	runRound(t, u)

	sent := node.transactions()
	if len(sent) != 1 {
		t.Fatalf("%d transactions sent, want 1: %v", len(sent), sent)
	}
	want := map[string]string{
		"from":     poolAddress,
		"to":       minerA,
		"value":    "0xde0b6b3a7640000", // 1e18 Wei
		"gas":      "0x5208",
		"gasPrice": "0xba43b7400",
	}
	for field, value := range want {
		if sent[0][field] != value {
			t.Errorf("tx %s is %q, want %q", field, sent[0][field], value)
		}
	}

	txHash := fmt.Sprintf("0x%064x", 1)
	expectAccount(t, backend, minerA, "0", "0", "1000000000")
	expectAccount(t, backend, minerB, "500000000", "", "")
	if all := members(backend, "payments:all"); len(all) != 1 || all[0] != txHash+":"+minerA+":1000000000" {
		t.Errorf("payments %v, want the one to %s", all, minerA)
	}
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}
	// the receipt came with the fourth lookup, and the round waited for it
	if got := node.receiptLookups(txHash); got != 4 {
		t.Errorf("receipt looked up %d times, want 4", got)
	}
}

func TestProcessLetsTheNodeChooseGasWithAutoGas(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)

	credit(t, backend, minerA, oneCoin)
	runRound(t, u)

	sent := node.transactions()
	if len(sent) != 1 {
		t.Fatalf("%d transactions sent, want 1", len(sent))
	}
	if _, ok := sent[0]["gas"]; ok {
		t.Errorf("gas sent with autoGas: %v", sent[0])
	}
	if _, ok := sent[0]["gasPrice"]; ok {
		t.Errorf("gasPrice sent with autoGas: %v", sent[0])
	}
}

func TestProcessSkipsPayeesThatAreNotAddresses(t *testing.T) {
	notAddresses := []string{
		zeroAddress,
		"0x0",
		"0x1234",
		"1111111111111111111111111111111111111111",    // no 0x
		"0x11111111111111111111111111111111111111111", // 41 digits
		"0xzz11111111111111111111111111111111111111",
		"0X1111111111111111111111111111111111111111",
		"worker",
	}
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)

	for _, login := range notAddresses {
		credit(t, backend, login, 2*oneCoin)
	}
	credit(t, backend, minerA, oneCoin)
	runRound(t, u)

	// the one real address is paid, in the same round
	if to := node.paidTo(); len(to) != 1 || to[0] != minerA {
		t.Fatalf("transactions sent to %v, want only %s", to, minerA)
	}
	expectAccount(t, backend, minerA, "0", "0", "1000000000")
	// nothing was debited, locked or left pending for the others
	for _, login := range notAddresses {
		expectAccount(t, backend, login, "2000000000", "", "")
	}
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}
}

func TestProcessStopsWaitingForATxThatIsNotMined(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.mine = false
	u := testProcessor(t, node, backend)
	u.receiptTimeout = 30 * time.Millisecond

	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, oneCoin)
	started := time.Now()
	runRound(t, u)

	// the round came back by itself, after the tx had been looked up for as long as configured
	if waited := time.Since(started); waited < u.receiptTimeout {
		t.Errorf("the round took %v, shorter than the receipt timeout %v", waited, u.receiptTimeout)
	}
	to := node.paidTo()
	if len(to) != 1 {
		t.Fatalf("transactions sent to %v, want one: no payout follows a tx that is not mined", to)
	}
	first, second := minerA, minerB
	if to[0] == minerB {
		first, second = minerB, minerA
	}
	txHash := fmt.Sprintf("0x%064x", 1)
	if node.receiptLookups(txHash) == 0 {
		t.Error("the receipt was never looked up")
	}
	// the payment that was sent stays recorded, and the other payee keeps its balance
	expectAccount(t, backend, first, "0", "0", "1000000000")
	expectAccount(t, backend, second, "1000000000", "", "")
	if all := members(backend, "payments:all"); len(all) != 1 || all[0] != txHash+":"+first+":1000000000" {
		t.Errorf("payments %v, want the one to %s", all, first)
	}
	expectNothingToResolve(t, backend)
	// not a halt: the next round pays the payee that was left
	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}

	node.set(func(n *fakeNode) { n.mine = true })
	runRound(t, u)
	if to := node.paidTo(); len(to) != 2 || to[1] != second {
		t.Fatalf("transactions sent to %v, want %s paid in the next round", to, second)
	}
	expectAccount(t, backend, second, "0", "0", "1000000000")
	expectNothingToResolve(t, backend)
}

// roundWithAnUnminedTx runs a round that sends one of two payouts, whose tx the node does not mine in
// time, and gives the payee paid and the one left.
func roundWithAnUnminedTx(t *testing.T, node *fakeNode, backend *storage.RedisClient, u *PayoutsProcessor) (first, second string) {
	t.Helper()
	node.set(func(n *fakeNode) { n.mine = false })
	u.receiptTimeout = 30 * time.Millisecond
	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, oneCoin)
	runRound(t, u)
	to := node.paidTo()
	if len(to) != 1 {
		t.Fatalf("transactions sent to %v, want one", to)
	}
	if to[0] == minerA {
		return minerA, minerB
	}
	return minerB, minerA
}

// A payout tx that was not mined in time keeps the next rounds from sending while the node still
// holds it unmined: a tx sent after it would take the next nonce and wait behind it, and each round
// would debit and write one more payment that is not made (it used to). The same holds while the node
// cannot be asked about it, and payouts do not halt. The round after it is mined pays the payee that
// was left.
func TestProcessSendsNothingWhileATxThatWasNotMinedWaits(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)
	first, second := roundWithAnUnminedTx(t, node, backend, u)
	txHash := fmt.Sprintf("0x%064x", 1)

	runRound(t, u) // the node holds the tx unmined
	node.set(func(n *fakeNode) { n.lookupError = "connection reset by peer" })
	runRound(t, u) // the node cannot be asked
	node.set(func(n *fakeNode) { n.lookupError = "" })
	runRound(t, u) // unmined again

	if to := node.paidTo(); len(to) != 1 {
		t.Fatalf("transactions sent to %v, want none after the tx that waits", to)
	}
	if got := node.count("eth_getTransactionByHash"); got != 2 {
		t.Errorf("the tx was looked up in the node's pool %d times, want once in each of the 2 rounds the node answered", got)
	}
	if got := node.count("net_peerCount"); got != 1 {
		t.Errorf("the peers were counted %d times, want only in the first round: the others pay no one", got)
	}
	expectAccount(t, backend, first, "0", "0", "1000000000")
	expectAccount(t, backend, second, "1000000000", "", "")
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}

	// mined: the next round pays the payee that was left, and the tx is not looked up again after
	node.set(func(n *fakeNode) { n.mine = true })
	runRound(t, u)
	if to := node.paidTo(); len(to) != 2 || to[1] != second {
		t.Fatalf("transactions sent to %v, want %s paid once the tx was mined", to, second)
	}
	expectAccount(t, backend, second, "0", "0", "1000000000")
	expectNothingToResolve(t, backend)
	if u.unconfirmed != nil {
		t.Errorf("the mined tx %s is still waited for", u.unconfirmed.txHash)
	}
	lookups := node.receiptLookups(txHash)
	runRound(t, u)
	if got := node.receiptLookups(txHash); got != lookups {
		t.Errorf("the mined tx was looked up %d more times", got-lookups)
	}
}

// A payout tx that was not mined in time and that the node no longer knows (it was dropped) halts
// payouts: its payee was debited but not paid, which the operator settles by hand (docs/PAYOUTS.md),
// and a new tx would take its nonce. Nothing more is sent, debited or locked, and the payment stays
// written as it was.
func TestProcessHaltsWhenATxThatWasNotMinedIsDropped(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)
	first, second := roundWithAnUnminedTx(t, node, backend, u)
	txHash := fmt.Sprintf("0x%064x", 1)

	node.set(func(n *fakeNode) { n.dropped = true })
	runRound(t, u)
	if !u.halt || u.lastFail == nil || !strings.Contains(u.lastFail.Error(), txHash) {
		t.Fatalf("halt %v with %v, want payouts halted for the dropped tx %s", u.halt, u.lastFail, txHash)
	}
	if to := node.paidTo(); len(to) != 1 {
		t.Fatalf("transactions sent to %v, want none after the dropped tx", to)
	}
	expectAccount(t, backend, first, "0", "0", "1000000000")
	expectAccount(t, backend, second, "1000000000", "", "")
	if all := members(backend, "payments:all"); len(all) != 1 || all[0] != txHash+":"+first+":1000000000" {
		t.Errorf("payments %v, want the one to %s", all, first)
	}
	expectNothingToResolve(t, backend)

	// halted: later rounds do not touch the node
	calls := node.totalCalls()
	runRound(t, u)
	if got := node.totalCalls(); got != calls {
		t.Errorf("the node was asked %d more times while payouts were halted", got-calls)
	}
}

func TestProcessGoesOnAfterAMinedTxThatFailed(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.status = "0x0" // the payee is a contract that throws
	u := testProcessor(t, node, backend)

	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, oneCoin)
	runRound(t, u)

	if to := node.paidTo(); len(to) != 2 {
		t.Fatalf("transactions sent to %v, want both payees", to)
	}
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}
}

func TestProcessHaltsWhenTheTxCannotBeSent(t *testing.T) {
	cases := map[string]func(n *fakeNode){
		"the node refuses the tx":     func(n *fakeNode) { n.sendError = "insufficient funds for gas * price + value" },
		"the node answers no tx hash": func(n *fakeNode) { n.zeroHash = true },
	}
	for name, breakNode := range cases {
		t.Run(name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			breakNode(node)
			u := testProcessor(t, node, backend)

			credit(t, backend, minerA, oneCoin)
			credit(t, backend, minerB, oneCoin)
			runRound(t, u)

			if !u.halt || u.lastFail == nil {
				t.Fatalf("halt %v with %v, want payouts halted with the node's error", u.halt, u.lastFail)
			}
			if node.sendError != "" && u.lastFail.Error() != node.sendError {
				t.Errorf("last failure %q, want %q", u.lastFail, node.sendError)
			}
			// one payee was debited and its payment is locked and pending, for RESOLVE_PAYOUT=1
			pending := members(backend, "payments:pending")
			if len(pending) != 1 {
				t.Fatalf("pending payments %v, want the one that failed", pending)
			}
			if v := lock(backend); v != pending[0] {
				t.Errorf("lock %q, want %q", v, pending[0])
			}
			login := strings.Split(pending[0], ":")[0]
			other := minerA
			if login == minerA {
				other = minerB
			}
			expectAccount(t, backend, login, "0", "1000000000", "")
			expectAccount(t, backend, other, "1000000000", "", "")
			if all := members(backend, "payments:all"); len(all) != 0 {
				t.Errorf("payments %v, want none", all)
			}
			if node.count("eth_getTransactionReceipt") != 0 {
				t.Error("a receipt was looked up for a tx that was not sent")
			}

			// halted: later rounds do not touch the node
			calls := node.totalCalls()
			runRound(t, u)
			if got := node.totalCalls(); got != calls {
				t.Errorf("the node was asked %d more times while payouts were halted", got-calls)
			}

			// the documented way out credits the payee back and unlocks
			u.resolvePayouts()
			expectAccount(t, backend, login, "1000000000", "0", "")
			expectNothingToResolve(t, backend)
		})
	}
}

func TestProcessSendsNothingWhenTheNodeIsNotReady(t *testing.T) {
	cases := map[string]struct {
		breakNode func(n *fakeNode)
		halt      bool
	}{
		"too few peers":              {func(n *fakeNode) { n.peers = 1 }, false},
		"the pool account is locked": {func(n *fakeNode) { n.locked = true }, false},
		"the pool balance is unread": {func(n *fakeNode) { n.balanceError = "header not found" }, false},
		"the pool account is short":  {func(n *fakeNode) { n.balance = big.NewInt(1) }, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			c.breakNode(node)
			u := testProcessor(t, node, backend)

			credit(t, backend, minerA, oneCoin)
			runRound(t, u)

			if to := node.paidTo(); len(to) != 0 {
				t.Errorf("transactions sent to %v, want none", to)
			}
			expectAccount(t, backend, minerA, "1000000000", "", "")
			expectNothingToResolve(t, backend)
			if u.halt != c.halt {
				t.Errorf("halt %v (%v), want %v", u.halt, u.lastFail, c.halt)
			}
		})
	}
}

func TestProcessReadsThePoolBalanceAgainInTheNextRound(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.balanceError = "connection reset by peer"
	u := testProcessor(t, node, backend)

	credit(t, backend, minerA, oneCoin)
	runRound(t, u)

	if to := node.paidTo(); len(to) != 0 {
		t.Fatalf("transactions sent to %v while the pool balance could not be read", to)
	}
	expectAccount(t, backend, minerA, "1000000000", "", "")
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}

	// the node answers again: the next round pays, with no restart and nothing to resolve
	node.set(func(n *fakeNode) { n.balanceError = "" })
	runRound(t, u)
	if to := node.paidTo(); len(to) != 1 || to[0] != minerA {
		t.Fatalf("transactions sent to %v, want %s paid in the next round", to, minerA)
	}
	expectAccount(t, backend, minerA, "0", "0", "1000000000")
	expectNothingToResolve(t, backend)
}

func TestValidatePayee(t *testing.T) {
	valid := []string{
		minerA,
		"0xabcdefABCDEF0123456789abcdefABCDEF012345",
		"0x000000000000000000000000000000000000dEaD",
	}
	for _, login := range valid {
		if err := validatePayee(login); err != nil {
			t.Errorf("%q rejected: %v", login, err)
		}
	}
	invalid := []string{
		"",
		zeroAddress,
		"0x0",
		"0",
		"0x1234",
		"1111111111111111111111111111111111111111",
		"0x11111111111111111111111111111111111111111",
		"0x111111111111111111111111111111111111111g",
		" 0x1111111111111111111111111111111111111111",
		"0x1111111111111111111111111111111111111111\n",
	}
	for _, login := range invalid {
		if err := validatePayee(login); err == nil {
			t.Errorf("%q accepted", login)
		}
	}
}

func TestReceiptTimeoutConfig(t *testing.T) {
	cases := map[string]time.Duration{
		`{"enabled": true, "interval": "120m"}`: defaultReceiptTimeout, // a config from before the option
		`{"receiptTimeout": ""}`:                defaultReceiptTimeout,
		`{"receiptTimeout": "90s"}`:             90 * time.Second,
		`{"receiptTimeout": "2h"}`:              2 * time.Hour,
		`{"receiptTimeout": "0s"}`:              defaultReceiptTimeout,
		`{"receiptTimeout": "-5m"}`:             defaultReceiptTimeout,
	}
	for config, want := range cases {
		var cfg PayoutsConfig
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			t.Fatalf("%s: %v", config, err)
		}
		if got := cfg.receiptTimeout(); got != want {
			t.Errorf("%s gives a receipt timeout of %v, want %v", config, got, want)
		}
	}
	if defaultReceiptTimeout <= txCheckInterval {
		t.Errorf("the default receipt timeout %v leaves no time to look the tx up every %v", defaultReceiptTimeout, txCheckInterval)
	}

	// like the other durations of the config, one that cannot be read stops the start
	defer func() {
		if recover() == nil {
			t.Error("a receiptTimeout that is not a duration was accepted")
		}
	}()
	PayoutsConfig{ReceiptTimeout: "soon"}.receiptTimeout()
}

package payouts

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/redis/go-redis/v9"

	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/storage/redistest"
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
	minerA      = "0x1111111111111111111111111111111111111111"
	minerB      = "0x2222222222222222222222222222222222222222"
	zeroAddress = "0x0000000000000000000000000000000000000000"

	oneCoin   = int64(1000000000) // in Shannon
	threshold = int64(500000000)

	// the pool account has sent this many transactions before a test begins
	firstNonce = uint64(40)
)

// The pool account of the tests. The fake node signs with its key, as a node does for an account
// that is unlocked there.
var (
	poolKey, _  = crypto.HexToECDSA(strings.Repeat("0", 63) + "1")
	poolAddress = strings.ToLower(crypto.PubkeyToAddress(poolKey.PublicKey).Hex())
)

// fakeNode is the node the payer talks to. It holds the pool account: it signs its transfers, takes
// signed transactions into its pool and mines them, or not. A transaction it holds or has mined is
// "already known" when it comes again, and one with the nonce of another it holds is turned down.
type fakeNode struct {
	sync.Mutex
	peers         int64
	locked        bool                     // the pool account cannot sign
	balance       *big.Int                 // of the pool account, in Wei
	balanceError  string                   // eth_getBalance fails with this message
	nonceError    string                   // eth_getTransactionCount fails with this message
	gas           uint64                   // what eth_estimateGas answers
	gasPrice      *big.Int                 // what eth_gasPrice answers
	noEstimateFor string                   // eth_estimateGas fails for a transfer to this address
	signError     string                   // eth_signTransaction fails with this message
	signOther     func(tx *types.LegacyTx) // changes the transfer before it is signed
	signWith      *ecdsa.PrivateKey        // signs with this key, not the pool account's
	onSign        func()                   // called once, when the next transfer is signed
	sendError     string                   // eth_sendRawTransaction fails with this message, and the tx is not taken
	loseSends     int                      // the next transactions are taken, and the answer is lost
	knownAs       string                   // how it turns down a tx that it holds, "already known" if empty
	hideTxs       int                      // the next eth_getTransactionByHash answers do not show a tx it holds
	mine          bool                     // a tx it holds gets a receipt
	mineAfter     int                      // lookups answered "not mined yet" before the receipt appears
	failFor       string                   // the transactions to this address fail when they are mined
	minedAgo      uint64                   // a receipt is first shown when its block is this deep
	receiptOf     string                   // the receipts say that they are of this tx
	lookupError   string                   // eth_getTransactionReceipt and eth_getTransactionByHash fail with this message
	head          uint64                   // eth_blockNumber
	headError     string                   // eth_blockNumber fails with this message
	onHead        func()                   // called once, before the next eth_blockNumber is answered
	// transactions of the pool account that are not payouts: they are in the chain from block
	// otherTxsAt on, and have the nonces from firstNonce on
	otherTxs   uint64
	otherTxsAt uint64

	signed  int                 // transfers signed
	sent    []map[string]string // the transactions taken, in order; one that is taken again is listed again
	pool    map[string]bool     // the hashes of the transactions it holds or has mined
	minedIn map[string]uint64   // the blocks they are mined in
	calls   map[string]int
	lookups map[string]int
}

func newFakeNode() *fakeNode {
	return &fakeNode{
		peers:    5,
		balance:  new(big.Int).Mul(big.NewInt(1000), util.Ether),
		gas:      21000,
		gasPrice: big.NewInt(1000000000),
		mine:     true,
		head:     1000,
		pool:     map[string]bool{},
		minedIn:  map[string]uint64{},
		calls:    map[string]int{},
		lookups:  map[string]int{},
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
	var strings1 []string
	json.Unmarshal(req.Params, &strings1)
	var objects []map[string]string
	json.Unmarshal(req.Params, &objects)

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
	case "eth_blockNumber":
		if n.headError != "" {
			fail(n.headError)
			break
		}
		if n.onHead != nil {
			n.onHead()
			n.onHead = nil
		}
		reply["result"] = hexutil.EncodeUint64(n.head)
	case "eth_gasPrice":
		reply["result"] = hexutil.EncodeBig(n.gasPrice)
	case "eth_estimateGas":
		if n.noEstimateFor != "" && objects[0]["to"] == n.noEstimateFor {
			fail("gas required exceeds allowance or always failing transaction")
			break
		}
		reply["result"] = hexutil.EncodeUint64(n.gas)
	case "eth_getTransactionCount":
		if n.nonceError != "" {
			fail(n.nonceError)
			break
		}
		count := firstNonce
		switch block := strings1[1]; block {
		case "pending":
			count += n.otherTxs + uint64(len(n.pool))
		case "latest":
			count += n.otherTxs
			if n.mine {
				count += uint64(len(n.pool))
			}
		default:
			if hexutil.MustDecodeUint64(block) >= n.otherTxsAt {
				count += n.otherTxs
			}
		}
		reply["result"] = hexutil.EncodeUint64(count)
	case "eth_signTransaction":
		p := objects[0]
		for _, field := range []string{"from", "to", "gas", "gasPrice", "value", "nonce"} {
			if p[field] == "" {
				fail(field + " not specified")
			}
		}
		switch {
		case reply["error"] != nil:
		case n.locked:
			fail("authentication needed: password or unlock")
		case n.signError != "":
			fail(n.signError)
		default:
			to := common.HexToAddress(p["to"])
			transfer := &types.LegacyTx{
				Nonce: hexutil.MustDecodeUint64(p["nonce"]), GasPrice: hexutil.MustDecodeBig(p["gasPrice"]),
				Gas: hexutil.MustDecodeUint64(p["gas"]), To: &to, Value: hexutil.MustDecodeBig(p["value"]),
			}
			if n.signOther != nil {
				n.signOther(transfer)
			}
			key := poolKey
			if n.signWith != nil {
				key = n.signWith
			}
			tx := types.MustSignNewTx(key, types.NewEIP155Signer(big.NewInt(329)), transfer)
			raw, _ := tx.MarshalBinary()
			n.signed++
			if n.onSign != nil {
				n.onSign()
				n.onSign = nil
			}
			reply["result"] = map[string]interface{}{"raw": hexutil.Encode(raw), "tx": map[string]string{"hash": tx.Hash().Hex()}}
		}
	case "eth_sendRawTransaction":
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(hexutil.MustDecode(strings1[0])); err != nil {
			fail("rlp: " + err.Error())
			break
		}
		hash, nonce := tx.Hash().Hex(), hexutil.EncodeUint64(tx.Nonce())
		taken := false
		for _, other := range n.sent {
			taken = taken || (other["nonce"] == nonce && other["hash"] != hash && n.pool[other["hash"]])
		}
		switch {
		case n.sendError != "":
			fail(n.sendError)
		case n.pool[hash] && n.knownAs != "":
			fail(n.knownAs)
		case n.pool[hash]:
			fail("already known")
		case taken:
			fail("replacement transaction underpriced")
		case tx.Nonce() < firstNonce+n.otherTxs:
			fail("nonce too low")
		}
		if reply["error"] != nil {
			break
		}
		from, _ := types.Sender(types.LatestSignerForChainID(tx.ChainId()), tx)
		n.pool[hash] = true
		n.sent = append(n.sent, map[string]string{
			"hash": hash, "nonce": nonce, "from": strings.ToLower(from.Hex()), "to": strings.ToLower(tx.To().Hex()),
			"value": hexutil.EncodeBig(tx.Value()), "gas": hexutil.EncodeUint64(tx.Gas()), "gasPrice": hexutil.EncodeBig(tx.GasPrice()),
		})
		if n.loseSends > 0 {
			n.loseSends--
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		reply["result"] = hash
	case "eth_getTransactionByHash":
		if n.lookupError != "" {
			fail(n.lookupError)
			break
		}
		reply["result"] = nil
		if n.hideTxs > 0 {
			n.hideTxs--
			break
		}
		if n.pool[strings1[0]] {
			tx := map[string]interface{}{"hash": strings1[0], "blockHash": nil} // waits to be mined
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
		reply["result"] = nil
		if !n.pool[strings1[0]] {
			break
		}
		n.lookups[strings1[0]]++
		if n.mine && n.lookups[strings1[0]] > n.mineAfter {
			if _, ok := n.minedIn[strings1[0]]; !ok {
				n.minedIn[strings1[0]] = n.head - n.minedAgo
			}
			receiptOf := strings1[0]
			if n.receiptOf != "" {
				receiptOf = n.receiptOf
			}
			status := "0x1"
			for _, tx := range n.sent {
				if tx["hash"] == strings1[0] && tx["to"] == n.failFor {
					status = "0x0"
				}
			}
			reply["result"] = map[string]string{
				"transactionHash": receiptOf,
				"blockHash":       "0x" + strings.Repeat("cd", 32),
				"blockNumber":     hexutil.EncodeUint64(n.minedIn[strings1[0]]),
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

// forget makes the node drop the transactions it holds, as after a restart without its journal.
func (n *fakeNode) forget() {
	n.set(func(n *fakeNode) { n.pool = map[string]bool{} })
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

// hashes lists the different transactions among those the node took, in order.
func (n *fakeNode) hashes() []string {
	var hashes []string
	seen := map[string]bool{}
	for _, tx := range n.transactions() {
		if !seen[tx["hash"]] {
			seen[tx["hash"]] = true
			hashes = append(hashes, tx["hash"])
		}
	}
	return hashes
}

// receiptLookups tells how many times the receipt of a tx the node holds was asked for.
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

// failingBackend is a second client on the test's Redis whose requests fail as faults says.
func failingBackend(t *testing.T, faults *redistest.Faults) *storage.RedisClient {
	t.Helper()
	backend := storage.NewRedisClient(&storage.Config{Endpoint: testRedis}, testPrefix)
	backend.Client().AddHook(faults)
	t.Cleanup(func() { backend.Client().Close() })
	return backend
}

// testProcessor is a payer on the node and the backend. A second one on the same two is the payer
// after a restart: it knows nothing but what is in the backend and in the node.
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
	if p, err := backend.GetPayout(); p != nil || err != nil {
		t.Errorf("a payout is under way: %+v, %v", p, err)
	}
}

// expectUnderWay checks that the payout of one coin to login is debited, locked and recorded with
// its signed transaction, and not written as paid. It gives the record.
func expectUnderWay(t *testing.T, backend *storage.RedisClient, login string) *storage.Payout {
	t.Helper()
	expectAccount(t, backend, login, "0", "1000000000", "")
	row := login + ":1000000000"
	if v := lock(backend); v != row {
		t.Errorf("lock %q, want %q", v, row)
	}
	if pending := members(backend, "payments:pending"); len(pending) != 1 || pending[0] != row {
		t.Errorf("pending payments %v, want %q", pending, row)
	}
	if all := members(backend, "payments:all"); len(all) != 0 {
		t.Errorf("payments %v, want none before the tx is mined", all)
	}
	p, err := backend.GetPayout()
	if err != nil || p == nil || p.Login != login || p.Amount != oneCoin || p.TxHash == "" || p.Raw == "" {
		t.Fatalf("the payout under way is %+v (%v), want one coin to %s with its signed transaction", p, err, login)
	}
	return p
}

// expectPaidOnce checks that login was paid one coin by exactly one transaction, which the node has.
func expectPaidOnce(t *testing.T, node *fakeNode, backend *storage.RedisClient, login string) {
	t.Helper()
	expectAccount(t, backend, login, "0", "0", "1000000000")
	var hashes []string
	for _, hash := range node.hashes() {
		for _, tx := range node.transactions() {
			if tx["hash"] == hash && tx["to"] == login {
				hashes = append(hashes, hash)
				break
			}
		}
	}
	if len(hashes) != 1 {
		t.Fatalf("%d different transactions to %s, want 1: %v", len(hashes), login, node.transactions())
	}
	if own := members(backend, "payments:"+login); len(own) != 1 || own[0] != hashes[0]+":1000000000" {
		t.Errorf("payments of %s are %v, want the one of tx %s", login, own, hashes[0])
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
		"nonce":    hexutil.EncodeUint64(firstNonce),
	}
	for field, value := range want {
		if sent[0][field] != value {
			t.Errorf("tx %s is %q, want %q", field, sent[0][field], value)
		}
	}

	txHash := sent[0]["hash"]
	expectAccount(t, backend, minerA, "0", "0", "1000000000")
	expectAccount(t, backend, minerB, "500000000", "", "")
	if all := members(backend, "payments:all"); len(all) != 1 || all[0] != txHash+":"+minerA+":1000000000" {
		t.Errorf("payments %v, want the one to %s", all, minerA)
	}
	expectPaidOnce(t, node, backend, minerA)
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}
	// the receipt came with the fourth lookup, and the round waited for it
	if got := node.receiptLookups(txHash); got != 4 {
		t.Errorf("receipt looked up %d times, want 4", got)
	}
	// the node signs, and is handed the signed transaction: it does not send on its own
	if got := node.count("eth_sendTransaction"); got != 0 {
		t.Errorf("eth_sendTransaction called %d times, want none", got)
	}
}

// With autoGas the transfer carries the node's gas estimate for it and the node's gas price, as when
// the node filled them in itself.
func TestProcessAsksTheNodeForGasWithAutoGas(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.gas = 30000
	node.gasPrice = big.NewInt(2000000000)
	u := testProcessor(t, node, backend)

	credit(t, backend, minerA, oneCoin)
	runRound(t, u)

	sent := node.transactions()
	if len(sent) != 1 {
		t.Fatalf("%d transactions sent, want 1", len(sent))
	}
	if sent[0]["gas"] != "0x7530" || sent[0]["gasPrice"] != "0x77359400" {
		t.Errorf("tx with gas %s and gas price %s, want the node's 0x7530 and 0x77359400", sent[0]["gas"], sent[0]["gasPrice"])
	}
	expectPaidOnce(t, node, backend, minerA)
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

// A payee the node finds no gas for (a contract that takes no coins) keeps its balance, with nothing
// locked, and the others are paid. Its transfer used to be sent anyway, and when the node refused
// it, payouts stayed locked and halted.
func TestProcessSkipsAPayeeTheNodeFindsNoGasFor(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.noEstimateFor = minerA
	u := testProcessor(t, node, backend)

	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, oneCoin)
	runRound(t, u)

	if to := node.paidTo(); len(to) != 1 || to[0] != minerB {
		t.Fatalf("transactions sent to %v, want only %s", to, minerB)
	}
	expectAccount(t, backend, minerA, "1000000000", "", "")
	expectPaidOnce(t, node, backend, minerB)
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}
}

// roundWithAnUnminedTx runs a round that sends one of two payouts, whose tx the node does not mine in
// time, and gives the payee whose payout is under way and the one left.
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

// A payout whose tx is not mined in time ends the round, and stays as it is: debited, locked and
// recorded with its transaction, and not written as paid. It used to be written as paid when it was
// sent. Once the tx is mined, the next round writes it and pays the payee that was left.
func TestProcessStopsWaitingForATxThatIsNotMined(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)
	started := time.Now()
	first, second := roundWithAnUnminedTx(t, node, backend, u)

	// the round came back by itself, after the tx had been looked up for as long as configured
	if waited := time.Since(started); waited < u.receiptTimeout {
		t.Errorf("the round took %v, shorter than the receipt timeout %v", waited, u.receiptTimeout)
	}
	p := expectUnderWay(t, backend, first)
	if node.receiptLookups(p.TxHash) == 0 {
		t.Error("the receipt was never looked up")
	}
	if p.Sent == 0 {
		t.Error("the record does not say that the tx was sent")
	}
	expectAccount(t, backend, second, "1000000000", "", "")
	// not a halt: the next round goes on
	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}

	node.set(func(n *fakeNode) { n.mine = true })
	runRound(t, u)
	if to := node.paidTo(); len(to) != 2 || to[1] != second {
		t.Fatalf("transactions sent to %v, want %s paid in the next round", to, second)
	}
	expectPaidOnce(t, node, backend, first)
	expectPaidOnce(t, node, backend, second)
	expectNothingToResolve(t, backend)
}

// A payout tx that was not mined in time keeps the next rounds from sending while the node still
// holds it unmined: a tx sent after it would take the next nonce and wait behind it. The same holds
// while the node cannot be asked about it, and payouts do not halt. The round after it is mined
// writes it as paid and pays the payee that was left.
func TestProcessSendsNothingWhileATxThatWasNotMinedWaits(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)
	first, second := roundWithAnUnminedTx(t, node, backend, u)
	txHash := node.hashes()[0]

	runRound(t, u) // the node holds the tx unmined
	node.set(func(n *fakeNode) { n.lookupError = "connection reset by peer" })
	runRound(t, u) // the node cannot be asked
	node.set(func(n *fakeNode) { n.lookupError = "" })
	runRound(t, u) // unmined again

	if sent := node.transactions(); len(sent) != 1 {
		t.Fatalf("%d transactions taken by the node, want none after the tx that waits: %v", len(sent), sent)
	}
	if got := node.count("eth_sendRawTransaction"); got != 1 {
		t.Errorf("the tx was handed to the node %d times, want once: the node holds it", got)
	}
	if got := node.signed; got != 1 {
		t.Errorf("%d transfers signed, want only the one that waits", got)
	}
	if got := node.count("net_peerCount"); got != 1 {
		t.Errorf("the peers were counted %d times, want only in the first round: the others pay no one", got)
	}
	if p := expectUnderWay(t, backend, first); p.TxHash != txHash {
		t.Errorf("the payout under way has tx %s, want %s", p.TxHash, txHash)
	}
	expectAccount(t, backend, second, "1000000000", "", "")
	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}

	// mined: the next round pays the payee that was left, and the tx is not looked up again after
	node.set(func(n *fakeNode) { n.mine = true })
	runRound(t, u)
	if to := node.paidTo(); len(to) != 2 || to[1] != second {
		t.Fatalf("transactions sent to %v, want %s paid once the tx was mined", to, second)
	}
	expectPaidOnce(t, node, backend, first)
	expectPaidOnce(t, node, backend, second)
	expectNothingToResolve(t, backend)
	lookups := node.receiptLookups(txHash)
	runRound(t, u)
	if got := node.receiptLookups(txHash); got != lookups {
		t.Errorf("the mined tx was looked up %d more times", got-lookups)
	}
}

// A payout tx that the node no longer holds (it restarted, or dropped the tx) is handed to it again:
// the same signed transaction, so that the payee is paid once whether or not the first one is still
// mined somewhere. It used to halt payouts for the operator, who had to tell by hand whether the
// payee was paid.
func TestProcessSendsATxAgainThatTheNodeDropped(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)
	first, second := roundWithAnUnminedTx(t, node, backend, u)

	node.forget()
	runRound(t, u)
	sent := node.transactions()
	if len(sent) != 2 || sent[1]["hash"] != sent[0]["hash"] || sent[1]["nonce"] != sent[0]["nonce"] {
		t.Fatalf("the node took %v, want the same transaction a second time", sent)
	}
	if got := node.signed; got != 1 {
		t.Errorf("%d transfers signed, want one: the tx is sent again as it was signed", got)
	}
	expectUnderWay(t, backend, first)
	expectAccount(t, backend, second, "1000000000", "", "")
	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}

	node.set(func(n *fakeNode) { n.mine = true })
	runRound(t, u)
	expectPaidOnce(t, node, backend, first)
	expectPaidOnce(t, node, backend, second)
	expectNothingToResolve(t, backend)
}

func TestProcessCreditsBackATxThatFailed(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.failFor = minerA // a contract that throws
	u := testProcessor(t, node, backend)

	// mined and failed: not paid, and not yet deep enough in the chain to be credited back
	credit(t, backend, minerA, oneCoin)
	runRound(t, u)
	p := expectUnderWay(t, backend, minerA)

	// one block short of cancelDepth, with a head that cannot be read, with a node that has no peers,
	// and with the receipt of another tx, nothing changes
	credit(t, backend, minerB, oneCoin)
	node.set(func(n *fakeNode) { n.head += cancelDepth - 1 })
	runRound(t, u)
	expectUnderWay(t, backend, minerA)
	node.set(func(n *fakeNode) { n.head, n.headError = n.head+1, "connection reset by peer" })
	runRound(t, u)
	expectUnderWay(t, backend, minerA)
	node.set(func(n *fakeNode) { n.headError, n.peers = "", 0 })
	runRound(t, u)
	expectUnderWay(t, backend, minerA)
	node.set(func(n *fakeNode) { n.peers, n.receiptOf = 5, "0x"+strings.Repeat("ab", 32) })
	runRound(t, u)
	expectUnderWay(t, backend, minerA)
	expectAccount(t, backend, minerB, "1000000000", "", "")

	// deep enough: the coins that never moved are the miner's again, and the others are paid
	node.set(func(n *fakeNode) { n.receiptOf = "" })
	runRound(t, u)
	expectAccount(t, backend, minerA, "1000000000", "0", "")
	expectPaidOnce(t, node, backend, minerB)
	expectNothingToResolve(t, backend)
	if all := members(backend, "payments:all"); len(all) != 1 || strings.Contains(all[0], p.TxHash) {
		t.Errorf("payments %v, want the one to %s", all, minerB)
	}
	if paid := backend.Client().HGet(context.Background(), testPrefix+":finances", "paid").Val(); paid != "1000000000" {
		t.Errorf("the pool has paid %q, want the one coin to %s", paid, minerB)
	}

	// every try costs the pool the gas: this run of the module does not try again, the next one does
	runRound(t, u)
	if to := node.paidTo(); len(to) != 2 {
		t.Fatalf("transactions sent to %v, want one to each payee", to)
	}
	expectAccount(t, backend, minerA, "1000000000", "0", "")
	node.set(func(n *fakeNode) { n.failFor = "" }) // the contract takes coins now
	runRound(t, testProcessor(t, node, backend))
	expectAccount(t, backend, minerA, "0", "0", "1000000000")
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}
}

// A payer that is started after the one whose tx failed credits it back, and does not try that payee
// again either.
func TestAFailedTxIsCreditedBackByTheNextPayer(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.failFor = minerA
	credit(t, backend, minerA, oneCoin)
	runRound(t, testProcessor(t, node, backend))
	expectUnderWay(t, backend, minerA)

	node.set(func(n *fakeNode) { n.head += cancelDepth })
	next := testProcessor(t, node, backend)
	if !next.mayStart() {
		t.Fatal("payouts do not start with a failed tx under way")
	}
	runRound(t, next)
	expectAccount(t, backend, minerA, "1000000000", "0", "")
	expectNothingToResolve(t, backend)
	if to := node.paidTo(); len(to) != 1 {
		t.Errorf("transactions sent to %v, want the one that failed", to)
	}
}

// A failed tx that is deep in the chain when the payer first sees its receipt (the node could not be
// asked for a while) is credited back in the round that sent it. The round goes on with the others,
// and does not count it as paid.
func TestAFailedTxSeenLateIsCreditedBackInTheSameRound(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	backend := testBackend(t)
	node := newFakeNode()
	node.failFor, node.minedAgo = minerA, cancelDepth
	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, oneCoin)
	runRound(t, testProcessor(t, node, backend))

	expectAccount(t, backend, minerA, "1000000000", "0", "")
	expectPaidOnce(t, node, backend, minerB)
	expectNothingToResolve(t, backend)
	if want := "Paid total 1000000000 Shannon to 1 of 2 payees"; !strings.Contains(logged.String(), want) {
		t.Errorf("the log does not say %q:\n%s", want, logged.String())
	}
}

// The credit of a failed tx is made once, also when it does not get to Redis or its answer is lost.
func TestAFailedTxIsCreditedBackOnceWhileRedisFails(t *testing.T) {
	for name, faults := range map[string]*redistest.Faults{
		"it does not get there": {Refuse: map[string]int{redistest.Script: 1}},
		"its answer is lost":    {Lose: map[string]int{redistest.Script: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			node.failFor = minerA
			credit(t, backend, minerA, oneCoin)
			runRound(t, testProcessor(t, node, backend))
			expectUnderWay(t, backend, minerA)
			node.set(func(n *fakeNode) { n.head += cancelDepth })

			u := testProcessor(t, node, failingBackend(t, faults))
			runRound(t, u)
			runRound(t, u)
			if got := faults.Sent(redistest.Script); got < 1 || faults.Refuse[redistest.Script]+faults.Lose[redistest.Script] != 0 {
				t.Fatalf("%d scripts sent and the fault was not used", got)
			}
			expectAccount(t, backend, minerA, "1000000000", "0", "")
			expectNothingToResolve(t, backend)
			if to := node.paidTo(); len(to) != 1 {
				t.Errorf("transactions sent to %v, want the one that failed", to)
			}
		})
	}
}

// While a failed tx is not deep in the chain, the chain can be rewritten and the same tx be mined
// again and pay. It is written as paid then, once, and nothing is credited back.
func TestAFailedTxThatPaysAfterAReorgIsWrittenAsPaid(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.failFor = minerA
	u := testProcessor(t, node, backend)
	credit(t, backend, minerA, oneCoin)
	runRound(t, u)
	expectUnderWay(t, backend, minerA)

	node.set(func(n *fakeNode) { n.failFor, n.head = "", n.head+cancelDepth })
	runRound(t, u)
	expectPaidOnce(t, node, backend, minerA)
	expectNothingToResolve(t, backend)
}

// The chain is rewritten right after the payer has seen the failed tx, and before it reads how deep it
// is: the same tx is mined again and pays. What the payer saw before does not count.
func TestAFailedTxThatPaysWhileItIsLookedUpIsNotCreditedBack(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.failFor = minerA
	u := testProcessor(t, node, backend)
	credit(t, backend, minerA, oneCoin)
	runRound(t, u)
	expectUnderWay(t, backend, minerA)

	node.set(func(n *fakeNode) { n.onHead = func() { n.failFor, n.head = "", n.head+2*cancelDepth } })
	runRound(t, u)
	expectUnderWay(t, backend, minerA)
	runRound(t, u)
	expectPaidOnce(t, node, backend, minerA)
	expectNothingToResolve(t, backend)
}

// The pool account pays the gas on top of the amount. While it does not hold both, nothing is signed,
// locked or debited, and the round after it was funded pays, without a restart.
func TestProcessCountsTheGasInWhatThePoolAccountHasToHold(t *testing.T) {
	for _, c := range []struct {
		name    string
		autoGas bool
		fee     int64 // in Wei
	}{
		{"the gas of the config", false, 21000 * 50000000000},
		{"the gas of the node", true, 21000 * 1000000000},
	} {
		t.Run(c.name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			enough := new(big.Int).Add(util.Ether, big.NewInt(c.fee))
			node.balance = new(big.Int).Sub(enough, big.NewInt(1))
			u := testProcessor(t, node, backend)
			u.config.AutoGas = c.autoGas

			credit(t, backend, minerA, oneCoin)
			runRound(t, u)
			if node.signed != 0 {
				t.Errorf("%d transfers signed that the pool account cannot pay for", node.signed)
			}
			expectAccount(t, backend, minerA, "1000000000", "", "")
			expectNothingToResolve(t, backend)
			if u.halt {
				t.Fatalf("payouts halted: %v", u.lastFail)
			}

			node.set(func(n *fakeNode) { n.balance = enough })
			runRound(t, u)
			expectPaidOnce(t, node, backend, minerA)
			expectNothingToResolve(t, backend)
		})
	}
}

// A payout whose tx the node does not take stays debited, locked and recorded, and every round hands
// the node that same transaction again: nothing more is signed or debited, payouts do not halt, and
// there is nothing to resolve by hand. It used to halt payouts in a locked state, with nothing kept
// of the transaction.
// An account that is short of the gas until the payee has earned more than it holds is one that cannot
// cover the amount: payouts halt, with nothing written. Topped up and started again, they pay it once.
func TestPayoutsHaltWhenAnAccountShortOfTheGasOwesMoreThanItHolds(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.balance = new(big.Int).Mul(big.NewInt(oneCoin-1), util.Shannon)
	u := testProcessor(t, node, backend)
	credit(t, backend, minerA, oneCoin-1)
	runRound(t, u)
	if u.halt {
		t.Fatalf("payouts halted while the account covers the amount: %v", u.lastFail)
	}

	credit(t, backend, minerA, oneCoin)
	runRound(t, u)
	node.set(func(n *fakeNode) { n.balance = new(big.Int).Mul(big.NewInt(2*oneCoin), util.Shannon) })
	runRound(t, u)
	if !u.halt || node.signed != 0 {
		t.Errorf("halted %v with %d transfers signed, want a halt that lasts, with none", u.halt, node.signed)
	}
	expectAccount(t, backend, minerA, "1000000000", "", "")
	expectNothingToResolve(t, backend)

	runRound(t, testProcessor(t, node, backend))
	expectPaidOnce(t, node, backend, minerA)
	expectNothingToResolve(t, backend)
}

// The node can hold a tx that its lookup does not show yet: one that a second payer handed to it a
// moment ago, or one it took behind an answer that was lost. Handed that tx again, the node turns it
// down as one it has, in the words of Gvbc and of Ovbc. That is the payout's transaction in the
// node: the payout goes on in the same round, and the tx is there once.
func TestProcessGoesOnWithATxTheNodeHasAlready(t *testing.T) {
	for _, knownAs := range []string{
		"already known",
		"Transaction with the same hash was already imported.",
	} {
		t.Run(knownAs, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			node.mine = false
			node.knownAs = knownAs
			u := testProcessor(t, node, backend)
			u.receiptTimeout = 30 * time.Millisecond
			credit(t, backend, minerA, oneCoin)
			runRound(t, u)
			p := expectUnderWay(t, backend, minerA)

			node.set(func(n *fakeNode) { n.mine, n.mineAfter, n.hideTxs = true, n.lookups[p.TxHash]+1, 1 })
			u.receiptTimeout = 5 * time.Second
			runRound(t, u)

			if got := node.count("eth_sendRawTransaction"); got != 2 {
				t.Errorf("the tx was handed to the node %d times, want twice: the lookup did not show it", got)
			}
			expectPaidOnce(t, node, backend, minerA)
			expectNothingToResolve(t, backend)
		})
	}
}

func TestProcessKeepsAPayoutWhoseTxTheNodeDoesNotTake(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.sendError = "insufficient funds for gas * price + value"
	u := testProcessor(t, node, backend)

	credit(t, backend, minerA, oneCoin)
	credit(t, backend, minerB, oneCoin)
	runRound(t, u)
	runRound(t, u)

	if u.halt {
		t.Fatalf("payouts halted: %v", u.lastFail)
	}
	if sent := node.transactions(); len(sent) != 0 {
		t.Fatalf("the node took %v, want nothing", sent)
	}
	if got := node.count("eth_sendRawTransaction"); got != 2 {
		t.Errorf("the tx was handed to the node %d times, want once in each round", got)
	}
	if got := node.signed; got != 1 {
		t.Errorf("%d transfers signed, want one", got)
	}
	pending := members(backend, "payments:pending")
	if len(pending) != 1 {
		t.Fatalf("pending payments %v, want the one that is under way", pending)
	}
	login := strings.Split(pending[0], ":")[0]
	other := minerA
	if login == minerA {
		other = minerB
	}
	p := expectUnderWay(t, backend, login)
	if p.Sent != 0 {
		t.Errorf("the record says the tx was sent at %d", p.Sent)
	}
	expectAccount(t, backend, other, "1000000000", "", "")

	// the node takes it: the same transaction, and then the other payee's
	node.set(func(n *fakeNode) { n.sendError = "" })
	runRound(t, u)
	if hashes := node.hashes(); len(hashes) != 2 || hashes[0] != p.TxHash {
		t.Fatalf("the node took %v, want the recorded tx %s and then one for %s", hashes, p.TxHash, other)
	}
	expectPaidOnce(t, node, backend, login)
	expectPaidOnce(t, node, backend, other)
	expectNothingToResolve(t, backend)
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
		"the nonce is unread":        {func(n *fakeNode) { n.nonceError = "header not found" }, false},
		"the node does not sign":     {func(n *fakeNode) { n.signError = "the method eth_signTransaction does not exist/is not available" }, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			c.breakNode(node)
			u := testProcessor(t, node, backend)

			credit(t, backend, minerA, oneCoin)
			runRound(t, u)

			if got := node.count("eth_sendRawTransaction"); got != 0 {
				t.Errorf("%d transactions handed to the node, want none", got)
			}
			expectAccount(t, backend, minerA, "1000000000", "", "")
			expectNothingToResolve(t, backend)
			if u.halt != c.halt {
				t.Errorf("halt %v (%v), want %v", u.halt, u.lastFail, c.halt)
			}
		})
	}
}

// What the node signed is read before anything is debited: a transfer to another address, of
// another amount, with another nonce, with data, or signed by another account is not sent, and the
// payee keeps its balance with nothing locked.
func TestProcessDebitsNothingForATransferTheNodeSignedDifferently(t *testing.T) {
	otherKey, _ := crypto.GenerateKey()
	other := common.HexToAddress(minerB)
	cases := map[string]func(n *fakeNode){
		"to another address": func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.To = &other } },
		"another amount":     func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.Value = big.NewInt(1) } },
		"another nonce":      func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.Nonce++ } },
		"more gas":           func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.Gas++ } },
		"a higher gas price": func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.GasPrice = big.NewInt(1000000001) } },
		"with data":          func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.Data = []byte{1} } },
		"a contract's birth": func(n *fakeNode) { n.signOther = func(tx *types.LegacyTx) { tx.To = nil } },
		"by another account": func(n *fakeNode) { n.signWith = otherKey },
	}
	for name, breakNode := range cases {
		t.Run(name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			breakNode(node)
			u := testProcessor(t, node, backend)

			credit(t, backend, minerA, oneCoin)
			runRound(t, u)

			if node.signed != 1 {
				t.Fatalf("%d transfers signed, want the one that is checked", node.signed)
			}
			if got := node.count("eth_sendRawTransaction"); got != 0 {
				t.Errorf("%d transactions handed to the node, want none", got)
			}
			expectAccount(t, backend, minerA, "1000000000", "", "")
			expectNothingToResolve(t, backend)
			if u.halt {
				t.Errorf("payouts halted: %v", u.lastFail)
			}
		})
	}
}

// A payee whose balance was paid out between the payer's look at it and the debit, by a second
// payer that runs by mistake, is skipped: nothing is debited or locked for it, its signed transfer is
// not sent, and the others are paid.
func TestProcessSkipsAPayeeWhoseBalanceWasPaidMeanwhile(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	u := testProcessor(t, node, backend)
	credit(t, backend, minerA, oneCoin)
	node.onSign = func() { credit(t, backend, minerA, 0) }
	runRound(t, u)

	if got := node.count("eth_sendRawTransaction"); got != 0 {
		t.Errorf("%d transactions handed to the node, want none", got)
	}
	expectAccount(t, backend, minerA, "0", "", "")
	expectNothingToResolve(t, backend)
	if u.halt {
		t.Errorf("payouts halted: %v", u.lastFail)
	}

	credit(t, backend, minerB, oneCoin)
	runRound(t, u)
	expectPaidOnce(t, node, backend, minerB)
	expectNothingToResolve(t, backend)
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

// A payer that stops at any point of a payout is followed by the next one without a hand's help:
// the payee is paid once, by one transaction, and nothing is left locked. Each case stops the first
// payer's round at one point (a request to Redis or to the node that fails there), then a payer that
// knows nothing of the first runs, as after a restart.
func TestAPayerThatStoppedIsFollowedWithoutPayingTwice(t *testing.T) {
	script := func(pass, refuse, lose int) *redistest.Faults {
		return &redistest.Faults{
			Pass:   map[string]int{redistest.Script: pass},
			Refuse: map[string]int{redistest.Script: refuse},
			Lose:   map[string]int{redistest.Script: lose},
		}
	}
	// A payout writes to Redis three times: it begins (1), notes that the tx was sent (2) and
	// finishes (3).
	cases := []struct {
		name   string
		faults *redistest.Faults
		node   func(n *fakeNode) // how the node is while the first payer runs
		// what the first payer leaves: "none" (nothing debited), "pending" or "paid"
		left   string
		taken  int // transactions the node has taken when the first payer stops
		signed int // transfers signed by the end
	}{
		{"before the debit: the write does not reach Redis", script(0, 1, 0), nil, "none", 0, 2},
		{"after the debit, when the answer to it is lost", script(0, 0, 1), nil, "pending", 0, 1},
		{"before the tx is sent: the node takes none", nil, func(n *fakeNode) { n.sendError = "connection refused" }, "pending", 0, 1},
		{"right after the tx is sent: the node's answer is lost", nil, func(n *fakeNode) { n.loseSends = 1 }, "pending", 1, 1},
		{"while the tx waits to be mined", nil, func(n *fakeNode) { n.mine = false }, "pending", 1, 1},
		{"when the tx is mined: the payment is not written", script(2, 1, 0), nil, "pending", 1, 1},
		{"after the payment is written, when the answer to it is lost", script(2, 0, 1), nil, "paid", 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			if c.node != nil {
				c.node(node)
			}
			credit(t, backend, minerA, oneCoin)

			firstBackend := backend
			if c.faults != nil {
				firstBackend = failingBackend(t, c.faults)
			}
			first := testProcessor(t, node, firstBackend)
			first.receiptTimeout = 30 * time.Millisecond
			runRound(t, first)

			switch c.left {
			case "none":
				expectAccount(t, backend, minerA, "1000000000", "", "")
				expectNothingToResolve(t, backend)
			case "pending":
				expectUnderWay(t, backend, minerA)
			case "paid":
				expectAccount(t, backend, minerA, "0", "0", "1000000000")
				expectNothingToResolve(t, backend)
			}
			if got := len(node.transactions()); got != c.taken {
				t.Fatalf("the node has taken %d transactions when the first payer stops, want %d", got, c.taken)
			}
			if first.halt {
				t.Errorf("the first payer halted: %v", first.lastFail)
			}

			// the node is well again, and a new payer starts
			node.set(func(n *fakeNode) { n.sendError, n.mine = "", true })
			next := testProcessor(t, node, backend)
			if !next.mayStart() {
				t.Fatal("the next payer does not start")
			}
			runRound(t, next)
			runRound(t, next)

			expectPaidOnce(t, node, backend, minerA)
			expectNothingToResolve(t, backend)
			if sent := node.transactions(); len(sent) != 1 || sent[0]["nonce"] != hexutil.EncodeUint64(firstNonce) {
				t.Errorf("the node took %v, want one transaction with the nonce %d", sent, firstNonce)
			}
			if node.signed != c.signed {
				t.Errorf("%d transfers signed, want %d", node.signed, c.signed)
			}
			if all := members(backend, "payments:all"); len(all) != 1 {
				t.Errorf("payments %v, want one", all)
			}
			if next.halt {
				t.Errorf("the next payer halted: %v", next.lastFail)
			}
		})
	}
}

// Two payers that run at the same time, which the pool's setup does not prevent, pay every payee
// once: one payout is under way at a time, whoever began it, and both follow that one.
func TestTwoPayersPayEachPayeeOnce(t *testing.T) {
	payees := []string{minerA, minerB, "0x3333333333333333333333333333333333333333", "0x4444444444444444444444444444444444444444"}
	for attempt := 0; attempt < 8 && !t.Failed(); attempt++ {
		backend := testBackend(t)
		node := newFakeNode()
		node.mineAfter = 2
		second := failingBackend(t, &redistest.Faults{})
		payers := []*PayoutsProcessor{testProcessor(t, node, backend), testProcessor(t, node, second)}
		for _, login := range payees {
			credit(t, backend, login, oneCoin)
		}

		// each payer runs round after round, until everyone is paid
		paid := func() bool {
			for _, login := range payees {
				if _, _, paid := account(second, login); paid != "1000000000" {
					return false
				}
			}
			return true
		}
		var wg sync.WaitGroup
		for _, u := range payers {
			wg.Add(1)
			go func(u *PayoutsProcessor) {
				defer wg.Done()
				for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline) && !paid(); {
					u.process()
				}
			}(u)
		}
		wg.Wait()

		for _, login := range payees {
			expectPaidOnce(t, node, backend, login)
		}
		expectNothingToResolve(t, backend)
		hashes := node.hashes()
		nonces := map[string]bool{}
		for _, tx := range node.transactions() {
			nonces[tx["nonce"]] = true
		}
		if len(hashes) != len(payees) || len(nonces) != len(payees) {
			t.Errorf("attempt %d: %d different transactions with %d nonces, want %d of each", attempt, len(hashes), len(nonces), len(payees))
		}
		if all := members(backend, "payments:all"); len(all) != len(payees) {
			t.Errorf("attempt %d: payments %v, want %d", attempt, all, len(payees))
		}
		for i, u := range payers {
			if u.halt {
				t.Errorf("attempt %d: payer %d halted: %v", attempt, i+1, u.lastFail)
			}
		}
	}
}

// RESOLVE_PAYOUT=1 settles the payout under way by its transaction in the chain. It writes a mined
// one as paid, leaves one that can still be mined, and credits back only one that cannot: another
// transaction of the pool account has its nonce, 30 blocks deep. It used to credit back whatever
// was pending without a look at the chain: a payment that had been made was then paid a second time.
func TestResolveSettlesAPayoutByItsTransaction(t *testing.T) {
	cases := []struct {
		name string
		node func(n *fakeNode)
		left string // "pending", "paid" or "back"
	}{
		{"the tx is mined", func(n *fakeNode) { n.mine = true }, "paid"},
		{"the tx waits in the node", func(n *fakeNode) {}, "pending"},
		{"the node cannot be asked", func(n *fakeNode) { n.lookupError = "connection reset by peer" }, "pending"},
		{"the node dropped the tx and its nonce is free", func(n *fakeNode) { n.pool = map[string]bool{} }, "pending"},
		{"another tx has the nonce, 29 blocks deep", func(n *fakeNode) {
			n.pool, n.otherTxs, n.otherTxsAt = map[string]bool{}, 1, n.head-29
		}, "pending"},
		{"another tx has the nonce, 30 blocks deep", func(n *fakeNode) {
			n.pool, n.otherTxs, n.otherTxsAt = map[string]bool{}, 1, n.head-30
		}, "back"},
		{"the tx is mined and failed, 29 blocks deep", func(n *fakeNode) {
			n.mine, n.failFor, n.minedIn[n.sent[0]["hash"]] = true, minerA, n.head-29
		}, "pending"},
		{"the tx is mined and failed, 30 blocks deep", func(n *fakeNode) {
			n.mine, n.failFor, n.minedIn[n.sent[0]["hash"]] = true, minerA, n.head-30
		}, "back"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			backend := testBackend(t)
			node := newFakeNode()
			node.mine = false
			u := testProcessor(t, node, backend)
			u.receiptTimeout = 30 * time.Millisecond
			credit(t, backend, minerA, oneCoin)
			runRound(t, u)
			expectUnderWay(t, backend, minerA)

			node.set(c.node)
			testProcessor(t, node, backend).resolvePayouts()

			switch c.left {
			case "pending":
				expectUnderWay(t, backend, minerA)
			case "paid":
				expectPaidOnce(t, node, backend, minerA)
				expectNothingToResolve(t, backend)
			case "back":
				expectAccount(t, backend, minerA, "1000000000", "0", "")
				expectNothingToResolve(t, backend)
				if all := members(backend, "payments:all"); len(all) != 0 {
					t.Errorf("payments %v, want none", all)
				}
				// a normal run pays it then, with the next nonce
				node.set(func(n *fakeNode) { n.mine, n.failFor = true, "" })
				next := testProcessor(t, node, backend)
				if !next.mayStart() {
					t.Fatal("payouts do not start after the resolve")
				}
				runRound(t, next)
				expectAccount(t, backend, minerA, "0", "0", "1000000000")
				sent := node.transactions()
				if len(sent) != 2 || sent[1]["nonce"] != hexutil.EncodeUint64(firstNonce+1) {
					t.Errorf("the node took %v, want a second transaction with the nonce %d", sent, firstNonce+1)
				}
			}
		})
	}
}

// What an older version left pending kept nothing of its transaction: RESOLVE_PAYOUT=1 credits it
// back and unlocks, as it did. A lock with nothing pending is taken away too: it used to stay, under
// the message that payouts were unlocked, and payouts did not start.
func TestResolveCreditsBackWhatAnOlderVersionLeft(t *testing.T) {
	ctx := context.Background()
	for _, pending := range []bool{true, false} {
		backend := testBackend(t)
		node := newFakeNode()
		c := backend.Client()
		c.Set(ctx, testPrefix+":payments:lock", minerA+":1000000000", 0)
		if pending {
			c.HSet(ctx, testPrefix+":miners:"+minerA, map[string]string{"balance": "0", "pending": "1000000000"})
			c.ZAdd(ctx, testPrefix+":payments:pending", redis.Z{Score: 1700000000, Member: minerA + ":1000000000"})
		} else {
			credit(t, backend, minerA, oneCoin)
		}

		u := testProcessor(t, node, backend)
		if u.mayStart() {
			t.Fatalf("pending %v: payouts start over what an older version left", pending)
		}
		u.resolvePayouts()
		if pending {
			expectAccount(t, backend, minerA, "1000000000", "0", "")
		} else {
			expectAccount(t, backend, minerA, "1000000000", "", "")
		}
		expectNothingToResolve(t, backend)
		if got := node.totalCalls(); got != 0 {
			t.Errorf("pending %v: the node was asked %d times about a payment without a transaction", pending, got)
		}
		if !u.mayStart() {
			t.Errorf("pending %v: payouts do not start after the resolve", pending)
		}
	}
}

// Payouts start with nothing under way and with a payout that this version recorded. They do not
// start when the record and the pending payments say different things.
func TestPayoutsStartOnlyFromAStateTheyKnow(t *testing.T) {
	backend := testBackend(t)
	node := newFakeNode()
	node.mine = false
	u := testProcessor(t, node, backend)
	u.receiptTimeout = 30 * time.Millisecond
	if !u.mayStart() {
		t.Fatal("payouts do not start with nothing under way")
	}
	credit(t, backend, minerA, oneCoin)
	runRound(t, u)
	expectUnderWay(t, backend, minerA)
	if !testProcessor(t, node, backend).mayStart() {
		t.Error("payouts do not start with a recorded payout under way")
	}
	backend.Client().ZAdd(context.Background(), testPrefix+":payments:pending", redis.Z{Score: 1700000000, Member: minerB + ":5"})
	if testProcessor(t, node, backend).mayStart() {
		t.Error("payouts start with a pending payment that is not the recorded payout")
	}
}

func TestCheckSignedTransfer(t *testing.T) {
	to := common.HexToAddress(minerA)
	transfer := &types.LegacyTx{Nonce: 7, GasPrice: big.NewInt(1), Gas: 21000, To: &to, Value: big.NewInt(5)}
	check := func(raw, from string) (string, error) {
		return checkSignedTransfer(raw, from, minerA, transfer.Value, big.NewInt(21000), transfer.GasPrice, transfer.Nonce)
	}
	for name, signer := range map[string]types.Signer{
		"for chain 329":  types.NewEIP155Signer(big.NewInt(329)),
		"for any chain":  types.HomesteadSigner{}, // as a node signs before EIP-155
		"for chain 3290": types.NewEIP155Signer(big.NewInt(3290)),
	} {
		tx := types.MustSignNewTx(poolKey, signer, transfer)
		raw, _ := tx.MarshalBinary()
		hash, err := check(hexutil.Encode(raw), poolAddress)
		if err != nil || hash != tx.Hash().Hex() {
			t.Errorf("signed %s: hash %s, %v; want %s", name, hash, err, tx.Hash().Hex())
		}
		// the addresses are compared whatever their case
		if _, err := check(hexutil.Encode(raw), "0x"+strings.ToUpper(poolAddress[2:])); err != nil {
			t.Errorf("signed %s: refused for the account in upper case: %v", name, err)
		}
		if _, err := check(hexutil.Encode(raw), poolAddress[2:]); err == nil {
			t.Errorf("signed %s: accepted for an account without 0x", name)
		}
	}
	for _, raw := range []string{"", "0x", "0x1234", "f86b"} {
		if hash, err := check(raw, poolAddress); err == nil {
			t.Errorf("%q read as the transfer %s", raw, hash)
		}
	}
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

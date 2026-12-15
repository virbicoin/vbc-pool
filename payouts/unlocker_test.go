package payouts

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/storage/redistest"
	"github.com/virbicoin/vbc-pool/util"
)

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func TestCalculateRewards(t *testing.T) {
	blockReward, _ := new(big.Rat).SetString("8000000000000000000")
	shares := map[string]int64{"0x0": 1000000, "0x1": 20000, "0x2": 5000, "0x3": 10, "0x4": 1}
	expectedRewards := map[string]int64{"0x0": 7804794290, "0x1": 156095886, "0x2": 39023971, "0x3": 78048, "0x4": 7805}
	totalShares := int64(1025011)

	rewards := calculateRewardsForShares(shares, totalShares, blockReward)
	expectedTotalAmount := int64(8000000000)

	totalAmount := int64(0)
	for login, amount := range rewards {
		totalAmount += amount

		if expectedRewards[login] != amount {
			t.Errorf("Amount for %v must be equal to %v vs %v", login, expectedRewards[login], amount)
		}
	}
	if totalAmount != expectedTotalAmount {
		t.Errorf("Total reward must be equal to block reward in Shannon: %v vs %v", expectedTotalAmount, totalAmount)
	}
}

func TestChargeFee(t *testing.T) {
	orig, _ := new(big.Rat).SetString("8000000000000000000")
	value, _ := new(big.Rat).SetString("8000000000000000000")
	expectedNewValue, _ := new(big.Rat).SetString("6000000000000000000")
	expectedFee, _ := new(big.Rat).SetString("2000000000000000000")
	newValue, fee := chargeFee(orig, 25.0)

	if orig.Cmp(value) != 0 {
		t.Error("Must not change original value")
	}
	if newValue.Cmp(expectedNewValue) != 0 {
		t.Error("Must charge and deduct correct fee")
	}
	if fee.Cmp(expectedFee) != 0 {
		t.Error("Must charge fee")
	}
}

func TestWeiToShannonInt64(t *testing.T) {
	wei, _ := new(big.Rat).SetString("1000000000000000000")
	origWei, _ := new(big.Rat).SetString("1000000000000000000")
	shannon := int64(1000000000)

	if weiToShannonInt64(wei) != shannon {
		t.Error("Must convert to Shannon")
	}
	if wei.Cmp(origWei) != 0 {
		t.Error("Must charge original value")
	}
}

func TestGetUncleReward(t *testing.T) {
	rewards := make(map[int64]string)
	expectedRewards := map[int64]string{
		1: "7000000000000000000",
		2: "6000000000000000000",
		3: "5000000000000000000",
		4: "4000000000000000000",
		5: "3000000000000000000",
		6: "2000000000000000000",
		7: "1000000000000000000",
	}
	for i := int64(1); i < 8; i++ {
		rewards[i] = getUncleReward(1, i+1).String()
	}
	for i, reward := range rewards {
		if expectedRewards[i] != rewards[i] {
			t.Errorf("Incorrect uncle reward for %v, expected %v vs %v", i, expectedRewards[i], reward)
		}
	}
}

func TestGetMinRewardUncleReward(t *testing.T) {
	// At block 16,800,000+ reward is 1 VBC, uncle rewards scale accordingly
	height := int64(16800000)
	rewards := make(map[int64]string)
	expectedRewards := map[int64]string{
		1: "875000000000000000",
		2: "750000000000000000",
		3: "625000000000000000",
		4: "500000000000000000",
		5: "375000000000000000",
		6: "250000000000000000",
		7: "125000000000000000",
	}
	for i := int64(1); i < 8; i++ {
		rewards[i] = getUncleReward(height, height+i).String()
	}
	for i, reward := range rewards {
		if expectedRewards[i] != rewards[i] {
			t.Errorf("Incorrect uncle reward for %v, expected %v vs %v", i, expectedRewards[i], reward)
		}
	}
}

func TestGetRewardForUngle(t *testing.T) {
	reward := getRewardForUncle(1).String()
	expectedReward := "250000000000000000"
	if expectedReward != reward {
		t.Errorf("Incorrect uncle bonus for height %v, expected %v vs %v", 1, expectedReward, reward)
	}
}

func TestGetMinRewardForUngle(t *testing.T) {
	// At block 16,800,000+ the reward is 1 VBC, uncle bonus = 1/32 VBC
	reward := getRewardForUncle(16800000).String()
	expectedReward := "31250000000000000"
	if expectedReward != reward {
		t.Errorf("Incorrect uncle bonus for height %v, expected %v vs %v", 16800000, expectedReward, reward)
	}
}

func TestMatchCandidate(t *testing.T) {
	gethBlock := &rpc.GetBlockReply{Hash: "0x12345A", Nonce: "0x1A"}
	parityBlock := &rpc.GetBlockReply{Hash: "0x12345A", SealFields: []string{"0x0A", "0x1A"}}
	candidate := &storage.BlockData{Nonce: "0x1a"}
	orphan := &storage.BlockData{Nonce: "0x1abc"}

	if !matchCandidate(gethBlock, candidate) {
		t.Error("Must match with nonce")
	}
	if !matchCandidate(parityBlock, candidate) {
		t.Error("Must match with seal fields")
	}
	if matchCandidate(gethBlock, orphan) {
		t.Error("Must not match with orphan with nonce")
	}
	if matchCandidate(parityBlock, orphan) {
		t.Error("Must not match orphan with seal fields")
	}

	block := &rpc.GetBlockReply{Hash: "0x12345A"}
	immature := &storage.BlockData{Hash: "0x12345a", Nonce: "0x0"}
	if !matchCandidate(block, immature) {
		t.Error("Must match with hash")
	}
}

// fakeChain is the node the unlocker reads. It has a block at every height up to head: one without
// uncles and with a nonce of its own, or the block a test has put there with mine. Such a block can
// include uncles, which the node gives by the block's height and their index, as a real node does.
type fakeChain struct {
	sync.Mutex
	head   int64
	blocks map[int64]map[string]interface{}
	uncles map[int64][]map[string]interface{}
}

type chainUncle struct {
	nonce  string
	height int64
}

// newFakeChain gives the chain and the URL it answers at.
func newFakeChain(t *testing.T, head int64) (*fakeChain, string) {
	c := &fakeChain{head: head, blocks: map[int64]map[string]interface{}{}, uncles: map[int64][]map[string]interface{}{}}
	server := httptest.NewServer(c)
	t.Cleanup(server.Close)
	return c, server.URL
}

func (c *fakeChain) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string        `json:"method"`
		Params []interface{} `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	number := func(i int) int64 {
		n, _ := strconv.ParseInt(strings.TrimPrefix(fmt.Sprint(req.Params[i]), "0x"), 16, 64)
		return n
	}
	c.Lock()
	defer c.Unlock()
	var result interface{}
	switch {
	case req.Method == "eth_getBlockByNumber" && req.Params[0] == "pending":
		result = map[string]string{"number": fmt.Sprintf("0x%x", c.head+1), "difficulty": "0x1"}
	case req.Method == "eth_getBlockByNumber":
		height := number(0)
		if height > c.head {
			break
		}
		if block, ok := c.blocks[height]; ok {
			result = block
			break
		}
		other := fmt.Sprintf("0xffff%012x", height)
		result = map[string]interface{}{
			"number": fmt.Sprintf("0x%x", height), "hash": hashOf(other), "nonce": other,
			"uncles": []string{}, "transactions": []interface{}{},
		}
	case req.Method == "eth_getUncleByBlockNumberAndIndex":
		if list, index := c.uncles[number(0)], int(number(1)); index < len(list) {
			result = list[index]
		}
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": 0, "result": result})
}

// hashOf makes up the hash of the block with a nonce.
func hashOf(nonce string) string {
	return "0x" + strings.Repeat("0", 64-len(nonce)+2) + nonce[2:]
}

// mine puts the block with nonce into the chain at height. It includes the given uncles.
func (c *fakeChain) mine(height int64, nonce string, uncles ...chainUncle) {
	c.Lock()
	defer c.Unlock()
	hashes := []string{}
	for _, u := range uncles {
		hashes = append(hashes, hashOf(u.nonce))
		c.uncles[height] = append(c.uncles[height], map[string]interface{}{
			"number": fmt.Sprintf("0x%x", u.height), "hash": hashOf(u.nonce), "nonce": u.nonce,
		})
	}
	c.blocks[height] = map[string]interface{}{
		"number": fmt.Sprintf("0x%x", height), "hash": hashOf(nonce), "nonce": nonce,
		"uncles": hashes, "transactions": []interface{}{},
	}
}

// testUnlocker is an unlocker that reads the chain at url and takes no fee, so that a round's
// finder who has all its shares is credited the whole reward.
func testUnlocker(url string, backend *storage.RedisClient) *BlockUnlocker {
	return NewBlockUnlocker(&UnlockerConfig{Depth: 32, ImmatureDepth: 16, Daemon: url, Timeout: "2s"}, backend)
}

// foundBlock records a block as the proxy does when the node takes a miner's solution: login's
// share ends the round, and the round is all login's own.
func foundBlock(t *testing.T, backend *storage.RedisClient, login, nonce string, height int64) {
	t.Helper()
	exist, err := backend.WriteBlock(login, "rig", []string{nonce, "0xaa" + nonce[2:], "0xbb"}, 1000, 5000, uint64(height), time.Hour)
	if err != nil || exist {
		t.Fatalf("Failed to record the block %s at %d: known=%v, %v", nonce, height, exist, err)
	}
}

// expectCredit checks what a miner, or the pool as a whole under the key finances, has as immature
// and as balance ("" for a field that was never written).
func expectCredit(t *testing.T, backend *storage.RedisClient, when, key, immature, balance string) {
	t.Helper()
	fields := backend.Client().HGetAll(context.Background(), testPrefix+":"+key).Val()
	if fields["immature"] != immature || fields["balance"] != balance {
		t.Errorf("%s: %s has immature %q and balance %q, want %q and %q", when, key, fields["immature"], fields["balance"], immature, balance)
	}
}

func shannonOf(wei string) *big.Int {
	amount, _ := new(big.Int).SetString(wei, 10)
	return amount.Div(amount, util.Shannon)
}

// Every case of the shared vectors goes through the unlocker as the pool runs it, with a chain to
// read and the rounds in Redis: the pool has found the case's block and each uncle in it, every one
// with a round that is all its finder's. Each finder is credited the case's amount, as immature
// first and to the balance when the block matures. The height the proxy recorded for a found block
// can be a block off (see unlockCandidates): the amount is the one of the heights in the chain, also
// when the recorded height is on the other side of the fork.
func TestUnlockerCreditsTheVectorsThroughBothStages(t *testing.T) {
	vectors := loadQuicheVectors(t)
	const blockNonce = "0x00000000000000b1"
	for _, off := range []int64{0, -1, 1} {
		for _, c := range vectors.Cases {
			t.Run(fmt.Sprintf("%s, recorded %+d", c.Name, off), func(t *testing.T) {
				backend := testBackend(t)
				chain, url := newFakeChain(t, c.Block+100)

				want := map[string]*big.Int{minerA: shannonOf(c.MinerWei)}
				total := new(big.Int).Set(want[minerA])
				var uncles []chainUncle
				for i, height := range c.Uncles {
					nonce, finder := fmt.Sprintf("0x%016x", 0xa0+i), fmt.Sprintf("0x%040x", 0xa0+i)
					foundBlock(t, backend, finder, nonce, height+off)
					uncles = append(uncles, chainUncle{nonce, height})
					want[finder] = shannonOf(c.UncleWei[i])
					total.Add(total, want[finder])
				}
				foundBlock(t, backend, minerA, blockNonce, c.Block+off)
				chain.mine(c.Block, blockNonce, uncles...)

				u := testUnlocker(url, backend)
				u.unlockPendingBlocks()
				for finder, amount := range want {
					expectCredit(t, backend, "immature", "miners:"+finder, amount.String(), "")
				}
				expectCredit(t, backend, "immature", "finances", total.String(), "")

				u.unlockAndCreditMiners()
				for finder, amount := range want {
					expectCredit(t, backend, "matured", "miners:"+finder, "0", amount.String())
				}
				expectCredit(t, backend, "matured", "finances", "0", total.String())
				if u.halt {
					t.Errorf("the unlocker halted: %v", u.lastFail)
				}
			})
		}
	}
}

// An unlocker that stops in the middle of its work leaves nothing to repair: the next one credits
// what is left, and nothing twice. The first unlocker here writes the first of three blocks, and
// the write of the second fails: it halts, as for any write that fails. Either Redis never got that
// write, or it carried it out and only the answer was lost. The unlocker started after it credits
// the rest. The same again when the blocks mature.
func TestUnlockerThatStoppedInTheMiddleIsFollowedWithoutACreditTwice(t *testing.T) {
	const reward = "8000000000" // 8 VBC in Shannon: the heights are below the fork
	for _, c := range []struct {
		name    string
		failure func() *redistest.Faults
		written int // blocks the stopped unlocker has written
	}{
		{"the write does not reach Redis", func() *redistest.Faults {
			return &redistest.Faults{Pass: map[string]int{redistest.Exec: 1}, Refuse: map[string]int{redistest.Exec: 1}}
		}, 1},
		{"the answer to the write is lost", func() *redistest.Faults {
			return &redistest.Faults{Pass: map[string]int{redistest.Exec: 1}, Lose: map[string]int{redistest.Exec: 1}}
		}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			backend := testBackend(t)
			chain, url := newFakeChain(t, 1200)
			finders := []string{minerA, minerB, "0x3333333333333333333333333333333333333333"}
			for i, finder := range finders {
				nonce := fmt.Sprintf("0x%016x", 0xb1+i)
				foundBlock(t, backend, finder, nonce, int64(1001+i))
				chain.mine(int64(1001+i), nonce)
			}
			// stopping is an unlocker whose second write to Redis fails
			stopping := func() *BlockUnlocker {
				failing := storage.NewRedisClient(&storage.Config{Endpoint: testRedis}, testPrefix)
				failing.Client().AddHook(c.failure())
				t.Cleanup(func() { failing.Client().Close() })
				return testUnlocker(url, failing)
			}
			credited := func(when string, immature, balance func(i int) string) {
				t.Helper()
				for i, finder := range finders {
					expectCredit(t, backend, when, "miners:"+finder, immature(i), balance(i))
				}
			}
			none := func(int) string { return "" }
			all := func(amount string) func(int) string { return func(int) string { return amount } }
			first := func(n int, amount, rest string) func(int) string {
				return func(i int) string {
					if i < n {
						return amount
					}
					return rest
				}
			}

			u := stopping()
			u.unlockPendingBlocks()
			if !u.halt {
				t.Fatal("the unlocker went on after a write that failed")
			}
			u.unlockPendingBlocks() // halted: it does nothing more
			credited("stopped", first(c.written, reward, ""), none)

			next := testUnlocker(url, backend)
			next.unlockPendingBlocks()
			next.unlockPendingBlocks()
			credited("after it", all(reward), none)
			expectCredit(t, backend, "after it", "finances", "24000000000", "")

			u = stopping()
			u.unlockAndCreditMiners()
			if !u.halt {
				t.Fatal("the unlocker went on after a write that failed")
			}
			credited("stopped while maturing", first(c.written, "0", reward), first(c.written, reward, ""))

			next = testUnlocker(url, backend)
			next.unlockAndCreditMiners()
			next.unlockAndCreditMiners()
			credited("matured", all("0"), all(reward))
			expectCredit(t, backend, "matured", "finances", "0", "24000000000")
			if next.halt {
				t.Errorf("the unlocker that followed halted: %v", next.lastFail)
			}
		})
	}
}

// Two unlockers that run at the same time, which the pool's setup does not prevent, credit every
// round once: through both stages, with the recorded height of the block a block off, so that the
// two also move the round's shares to their new key at the same time.
func TestTwoUnlockersAtOnceCreditEachRoundOnce(t *testing.T) {
	const reward = "8000000000"
	for round := 0; round < 15 && !t.Failed(); round++ {
		backend := testBackend(t)
		chain, url := newFakeChain(t, 1200)
		foundBlock(t, backend, minerA, "0x00000000000000b1", 1001)
		chain.mine(1002, "0x00000000000000b1")

		second := storage.NewRedisClient(&storage.Config{Endpoint: testRedis}, testPrefix)
		unlockers := []*BlockUnlocker{testUnlocker(url, backend), testUnlocker(url, second)}
		both := func(run func(u *BlockUnlocker)) {
			var wg sync.WaitGroup
			for _, u := range unlockers {
				wg.Add(1)
				go func(u *BlockUnlocker) {
					defer wg.Done()
					run(u)
				}(u)
			}
			wg.Wait()
		}
		when := fmt.Sprintf("round %d", round)
		both(func(u *BlockUnlocker) { u.unlockPendingBlocks() })
		expectCredit(t, backend, when+", immature", "miners:"+minerA, reward, "")
		expectCredit(t, backend, when+", immature", "finances", reward, "")
		both(func(u *BlockUnlocker) { u.unlockAndCreditMiners() })
		expectCredit(t, backend, when+", matured", "miners:"+minerA, "0", reward)
		expectCredit(t, backend, when+", matured", "finances", "0", reward)
		for i, u := range unlockers {
			if u.halt {
				t.Errorf("%s: unlocker %d halted: %v", when, i+1, u.lastFail)
			}
		}
		second.Client().Close()
	}
}

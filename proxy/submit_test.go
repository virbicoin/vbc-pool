package proxy

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage/redistest"
)

// roundSharesOf is what the proxy has credited to the current round so far.
func roundSharesOf(t *testing.T, s *ProxyServer, prefix string) int64 {
	t.Helper()
	n, err := s.backend.Client().HGet(context.Background(), prefix+":stats", "roundShares").Int64()
	if err != nil && err != redis.Nil {
		t.Fatal(err)
	}
	return n
}

// blockCandidatesOf is how many blocks the proxy has recorded as found.
func blockCandidatesOf(t *testing.T, s *ProxyServer, prefix string) int64 {
	t.Helper()
	n, err := s.backend.Client().ZCard(context.Background(), prefix+":blocks:candidates").Result()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// errorMessage is the message of the error in a reply, or "" when it has none.
func errorMessage(resp JSONRpcResp) string {
	e, _ := resp.Error.(map[string]interface{})
	m, _ := e["message"].(string)
	return m
}

// quickBlockResubmits shortens the pause between two attempts to submit a block for one test.
func quickBlockResubmits(t *testing.T) {
	pause := blockSubmitPause
	blockSubmitPause = time.Millisecond
	t.Cleanup(func() { blockSubmitPause = pause })
}

// submitOverStratum logs in on port p and sends the solution of mainnet block 30000 as a share.
func submitOverStratum(t *testing.T, s *ProxyServer, p *port) JSONRpcResp {
	t.Helper()
	c := dialStratum(t, s, p)
	if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
		t.Fatalf("login: %+v", resp)
	}
	return c.call(t, "eth_submitWork", mainnetShare()...)
}

// A share that comes before any work (the node has not answered since the start) is turned away
// with "Work not ready", over stratum and HTTP, and credits nothing. It used to stop the proxy: the
// share was checked against a template that did not exist.
func TestAShareBeforeAnyWorkIsTurnedAway(t *testing.T) {
	s, low, _, prefix := testPortsProxyWithoutWork(t)
	if resp := submitOverStratum(t, s, low); errorMessage(resp) != "Work not ready" {
		t.Errorf("stratum: the share answered %+v, want the error Work not ready", resp)
	}
	body := `{"jsonrpc":"2.0","id":3,"method":"eth_submitWork","params":["` + strings.Join(mainnetShare(), `","`) + `"]}`
	if resp := post(t, s, low, body); errorMessage(resp) != "Work not ready" {
		t.Errorf("HTTP: the share answered %+v, want the error Work not ready", resp)
	}
	if got := roundSharesOf(t, s, prefix); got != 0 {
		t.Errorf("round shares %d, want none", got)
	}
}

// A block's solution goes to the node that gave out the work, even when the proxy has moved to
// another upstream since: that one does not know the work and would turn the block down. It used to
// go to whichever upstream was current.
func TestABlockGoesToTheNodeThatGaveOutItsWork(t *testing.T) {
	s, _, high, node, prefix := testCappedProxy(t)
	// The other upstream holds the same work, so that the read of the work after the block finds
	// nothing new and no new job comes between the share and its answer.
	other := &fakeNode{calls: map[string]int{}}
	node.Lock()
	other.work = node.work
	node.Unlock()
	server := httptest.NewServer(other)
	t.Cleanup(server.Close)
	// the proxy has moved to the other upstream since it read the work
	s.upstreams = []*rpc.RPCClient{rpc.NewRPCClient("other", server.URL, "5s"), s.upstreams[0]}

	if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
		t.Fatalf("the block's solution answered %+v, want true", resp)
	}
	if got := node.count("eth_submitWork"); got != 1 {
		t.Errorf("the node that gave out the work was sent %d blocks, want 1", got)
	}
	if got := other.count("eth_submitWork"); got != 0 {
		t.Errorf("the other upstream was sent %d blocks, want none", got)
	}
	if got := blockCandidatesOf(t, s, prefix); got != 1 {
		t.Errorf("%d block candidates, want 1", got)
	}
}

// A block's solution goes to the node again while it gives no answer, and is recorded as a block
// when an attempt gets through. It used to be dropped after one failed attempt.
func TestABlockIsSentAgainWhileTheNodeGivesNoAnswer(t *testing.T) {
	quickBlockResubmits(t)
	s, _, high, node, prefix := testCappedProxy(t)
	node.Lock()
	node.failSubmits = blockSubmitAttempts - 1
	node.Unlock()

	if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
		t.Fatalf("the block's solution answered %+v, want true", resp)
	}
	if got := node.count("eth_submitWork"); got != blockSubmitAttempts {
		t.Errorf("the node was sent the block %d times, want %d", got, blockSubmitAttempts)
	}
	if got := blockCandidatesOf(t, s, prefix); got != 1 {
		t.Errorf("%d block candidates, want 1", got)
	}
}

// workHeightLookups is how many times the node was asked for its block at the height of the work
// (30000), where the proxy looks for a solution whose answer may have been lost.
func workHeightLookups(node *fakeNode) int {
	return node.count("eth_getBlockByNumber(0x7530)")
}

// A block's solution whose answer was lost, while the node made the block of it: the next attempt is
// turned down, as Ovbc does for a block already in its chain. The node's block at the work's height
// has the solution's nonce and mix digest, so the solution is recorded as a block, also when the node
// gives that block only at the second look (it was still importing it). It used to be credited as a
// share: the block's reward went to the pool account, and to none of the miners.
func TestABlockWhoseAnswerWasLostIsRecordedFromTheNodesChain(t *testing.T) {
	quickBlockResubmits(t)
	for _, c := range []struct {
		name      string
		importLag int
	}{
		{"in the chain", 0},
		{"in the chain at the second look", 1},
	} {
		s, _, high, node, prefix := testCappedProxy(t)
		node.Lock()
		node.loseAnswers = 1
		node.importLag = c.importLag
		node.Unlock()

		if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
			t.Fatalf("%s: the block's solution answered %+v, want true", c.name, resp)
		}
		if got := node.count("eth_submitWork"); got != 2 {
			t.Errorf("%s: the node was sent the block %d times, want 2", c.name, got)
		}
		if got := workHeightLookups(node); got != 1+c.importLag {
			t.Errorf("%s: the block at the work's height was looked up %d times, want %d", c.name, got, 1+c.importLag)
		}
		if got := blockCandidatesOf(t, s, prefix); got != 1 {
			t.Errorf("%s: %d block candidates, want 1", c.name, got)
		}
		// a block ends the round: its shares go with the block, and none is left in the round
		if got := roundSharesOf(t, s, prefix); got != 0 {
			t.Errorf("%s: round shares %d, want none after the block", c.name, got)
		}
	}
}

// A block's solution whose first attempt got no answer, and that the node then turns down while its
// block at the work's height is another one (another miner's block came first), is a share: it is
// answered as valid and credited with the share difficulty, and no block is recorded.
func TestABlockThatLostToAnotherBlockIsCreditedAsAShare(t *testing.T) {
	quickBlockResubmits(t)
	shareDiff := mainnetBlocks[1].difficulty.Int64()
	s, _, high, node, prefix := testCappedProxy(t)
	node.Lock()
	node.failSubmits = 1
	node.rejectBlocks = true
	node.chain = map[string]map[string]interface{}{"0x7530": {
		"number": "0x7530", "nonce": "0x0000000000000001", "mixHash": mainnetShare()[2], "transactions": []string{}, "uncles": []string{},
	}}
	node.Unlock()

	if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
		t.Fatalf("the block's solution answered %+v, want true", resp)
	}
	if got := node.count("eth_submitWork"); got != 2 {
		t.Errorf("the node was sent the block %d times, want 2", got)
	}
	if got := workHeightLookups(node); got != 1 {
		t.Errorf("the block at the work's height was looked up %d times, want 1", got)
	}
	if got := blockCandidatesOf(t, s, prefix); got != 0 {
		t.Errorf("%d block candidates, want none", got)
	}
	if got := roundSharesOf(t, s, prefix); got != shareDiff {
		t.Errorf("round shares %d, want the share's difficulty %d", got, shareDiff)
	}
}

// A block's solution that the node turns down, or never answers for, is still a valid share: it is
// answered as valid and credited with the share difficulty, and no block is recorded. It used to
// count as an invalid share when the node turned it down, and to credit nothing when the node gave
// no answer. A solution turned down at the first attempt (which reached the node) is not looked for
// in the chain; one never answered for is, once.
func TestABlockTheNodeDoesNotTakeIsCreditedAsAShare(t *testing.T) {
	quickBlockResubmits(t)
	shareDiff := mainnetBlocks[1].difficulty.Int64() // the high port's share difficulty for this work
	for _, c := range []struct {
		name     string
		set      func(*fakeNode)
		attempts int
		lookups  int
	}{
		{"turned down", func(n *fakeNode) { n.rejectBlocks = true }, 1, 0},
		{"no answer", func(n *fakeNode) { n.failSubmits = blockSubmitAttempts + 1 }, blockSubmitAttempts, 1},
	} {
		s, _, high, node, prefix := testCappedProxy(t)
		node.Lock()
		c.set(node)
		node.Unlock()

		if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
			t.Errorf("%s: the block's solution answered %+v, want true", c.name, resp)
		}
		if got := node.count("eth_submitWork"); got != c.attempts {
			t.Errorf("%s: the node was sent the block %d times, want %d", c.name, got, c.attempts)
		}
		if got := workHeightLookups(node); got != c.lookups {
			t.Errorf("%s: the block at the work's height was looked up %d times, want %d", c.name, got, c.lookups)
		}
		if got := blockCandidatesOf(t, s, prefix); got != 0 {
			t.Errorf("%s: %d block candidates, want none", c.name, got)
		}
		if got := roundSharesOf(t, s, prefix); got != shareDiff {
			t.Errorf("%s: round shares %d, want the share's difficulty %d", c.name, got, shareDiff)
		}
	}
}

// quickBlockRecords shortens the pause between two attempts to record a block for one test.
func quickBlockRecords(t *testing.T) {
	pause := blockRecordPause
	blockRecordPause = time.Millisecond
	t.Cleanup(func() { blockRecordPause = pause })
}

// A block the node took is recorded once, with its round, however the first writes to Redis go: one
// that does not reach Redis is written again, and one whose answer was lost is found there at the
// next attempt and left alone. The miner is answered that the share is valid, and the node is not
// sent the block again. The record used to be written once: a block whose write failed was credited
// to no one.
func TestAFoundBlockIsRecordedOnceWhileRedisFails(t *testing.T) {
	quickBlockRecords(t)
	shareDiff := mainnetBlocks[1].difficulty.Int64()
	for _, c := range []struct {
		name         string
		refuse, lose int
		writes       int
	}{
		{"two writes do not reach Redis", 2, 0, 3},
		{"the answer of the write is lost", 0, 1, 2},
		{"a write does not reach Redis and the answer of the next is lost", 1, 1, 3},
	} {
		s, _, high, node, prefix := testCappedProxy(t)
		faults := &redistest.Faults{Refuse: map[string]int{redistest.Script: c.refuse}, Lose: map[string]int{redistest.Script: c.lose}}
		s.backend.Client().AddHook(faults)

		if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
			t.Fatalf("%s: the block's solution answered %+v, want true", c.name, resp)
		}
		if got := faults.Sent(redistest.Script); got != c.writes {
			t.Errorf("%s: the block was written %d times, want %d", c.name, got, c.writes)
		}
		if got := node.count("eth_submitWork"); got != 1 {
			t.Errorf("%s: the node was sent the block %d times, want 1", c.name, got)
		}
		candidates, err := s.backend.GetCandidates(30001)
		if err != nil || len(candidates) != 1 {
			t.Fatalf("%s: %d block candidates (%v), want 1", c.name, len(candidates), err)
		}
		if got := candidates[0].TotalShares; got != shareDiff {
			t.Errorf("%s: the block's round has %d shares, want the finder's %d once", c.name, got, shareDiff)
		}
		if got := roundSharesOf(t, s, prefix); got != 0 {
			t.Errorf("%s: round shares %d, want none after the block", c.name, got)
		}
		found, _ := s.backend.Client().HGet(context.Background(), prefix+":miners:"+testLogin, "blocksFound").Result()
		if found != "1" {
			t.Errorf("%s: the miner has found %q blocks, want 1", c.name, found)
		}
	}
}

// When Redis takes no write until the window is over, the miner is still answered (the share was
// valid) and no block is recorded.
func TestAFoundBlockThatRedisNeverTakesIsNotRecorded(t *testing.T) {
	quickBlockRecords(t)
	window := blockRecordWindow
	blockRecordWindow = 20 * time.Millisecond
	t.Cleanup(func() { blockRecordWindow = window })

	s, _, high, _, prefix := testCappedProxy(t)
	faults := &redistest.Faults{Refuse: map[string]int{redistest.Script: 1 << 30}}
	s.backend.Client().AddHook(faults)
	if resp := submitOverStratum(t, s, high); resp.Result != true || resp.Error != nil {
		t.Fatalf("the block's solution answered %+v, want true", resp)
	}
	if got := faults.Sent(redistest.Script); got < 2 {
		t.Errorf("the block was written %d times, want more than one attempt within the window", got)
	}
	if got := blockCandidatesOf(t, s, prefix); got != 0 {
		t.Errorf("%d block candidates, want none", got)
	}
}

// The block is recorded before the proxy reads the new work: the node has the block, and a proxy that
// stops in between would leave it credited to no one. It used to read the work first.
func TestAFoundBlockIsRecordedBeforeTheNewWorkIsRead(t *testing.T) {
	s, _, high, node, prefix := testCappedProxy(t)
	node.Lock()
	node.holdWork = 1
	node.release = make(chan struct{})
	node.Unlock()

	c := dialStratum(t, s, high)
	if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
		t.Fatalf("login: %+v", resp)
	}
	req, _ := json.Marshal(map[string]interface{}{"id": 1, "method": "eth_submitWork", "params": mainnetShare()})
	if _, err := c.conn.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}
	// the proxy is reading the new work, and the node keeps its answer back
	for deadline := time.Now().Add(10 * time.Second); node.count("eth_getWork") == 0; {
		if time.Now().After(deadline) {
			close(node.release)
			t.Fatal("the proxy did not ask for new work after the block")
		}
		time.Sleep(time.Millisecond)
	}
	recorded := blockCandidatesOf(t, s, prefix)
	close(node.release)
	if recorded != 1 {
		t.Errorf("%d block candidates while the new work was being read, want the block recorded by then", recorded)
	}
	if resp := c.read(t); resp.Result != true || resp.Error != nil {
		t.Errorf("the block's solution answered %+v, want true", resp)
	}
}

package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virbicoin/vbc-pool/rpc"
)

// fakeNode answers eth_getWork with the work it holds, and the pending block of height 0x10. It
// takes every block (eth_submitWork answers true) unless rejectBlocks is set, and gives no answer to
// the next failSubmits blocks (a reply that is not JSON, as from a proxy in front of a node that is
// down).
//
// chain holds the blocks it gives for a height (eth_getBlockByNumber with that number), and the
// pending block for any other. The next loseAnswers blocks it takes go into chain at the work's height
// with their answer lost (as for failSubmits), and it turns the same solution down afterwards, as Ovbc
// does for a block already in its chain. The next importLag reads of that height answer null, as from
// a node that has not imported the block yet.
//
// The next holdWork answers to eth_getWork are kept back, with the work of that moment, until release
// is closed: a refresh that is still on its way while the node already has newer work.
type fakeNode struct {
	sync.Mutex
	work         []string
	calls        map[string]int
	rejectBlocks bool
	failSubmits  int
	chain        map[string]map[string]interface{}
	loseAnswers  int
	importLag    int
	holdWork     int
	release      chan struct{}
}

func (n *fakeNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string        `json:"method"`
		Params []interface{} `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	n.Lock()
	defer n.Unlock()
	key := req.Method
	if req.Method == "eth_getBlockByNumber" && len(req.Params) > 0 {
		key = fmt.Sprintf("%s(%v)", req.Method, req.Params[0])
	}
	n.calls[key]++
	var result interface{}
	switch req.Method {
	case "eth_getWork":
		result = n.work
		if n.holdWork > 0 {
			n.holdWork--
			n.Unlock()
			<-n.release
			n.Lock()
		}
	case "eth_getBlockByNumber":
		height := fmt.Sprint(req.Params[0])
		if len(n.work) > 3 && height == n.work[3] && n.importLag > 0 {
			n.importLag--
			break // null
		}
		if block, ok := n.chain[height]; ok {
			result = block
			break
		}
		result = map[string]interface{}{"number": "0x10", "difficulty": "0x3e8", "transactions": []string{}, "uncles": []string{}}
	case "eth_blockNumber":
		result = "0xf"
	case "eth_submitWork":
		if n.failSubmits > 0 {
			n.failSubmits--
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		nonce, mixDigest := fmt.Sprint(req.Params[0]), fmt.Sprint(req.Params[2])
		if n.loseAnswers > 0 {
			n.loseAnswers--
			if n.chain == nil {
				n.chain = map[string]map[string]interface{}{}
			}
			n.chain[n.work[3]] = map[string]interface{}{
				"number": n.work[3], "nonce": nonce, "mixHash": mixDigest, "transactions": []string{}, "uncles": []string{},
			}
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		if block, ok := n.chain[n.work[3]]; ok && block["nonce"] == nonce {
			result = false // already in its chain
			break
		}
		result = !n.rejectBlocks
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"jsonrpc": "2.0", "id": 0, "result": result})
}

func (n *fakeNode) count(key string) int {
	n.Lock()
	defer n.Unlock()
	return n.calls[key]
}

func (n *fakeNode) setWork(work ...string) {
	n.Lock()
	defer n.Unlock()
	n.work = work
}

func testProxy(t *testing.T, node *fakeNode) *ProxyServer {
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	return &ProxyServer{
		config:    &Config{Proxy: Proxy{Difficulty: 2000000000}},
		upstreams: []*rpc.RPCClient{rpc.NewRPCClient("node", server.URL, "2s")},
	}
}

const target = "0x0000000000000000000000000000000000000000000000000000000000ffffff"

// seal hashes as the node gives them (the proxy logs their first ten characters)
var (
	headerA = "0x" + strings.Repeat("a", 64)
	headerB = "0x" + strings.Repeat("b", 64)
	seed    = "0x" + strings.Repeat("5", 64)
)

func TestFetchBlockTemplateReadsThePendingBlockForNewWorkOnly(t *testing.T) {
	node := &fakeNode{calls: map[string]int{}}
	node.setWork(headerA, seed, target, "0x11")
	s := testProxy(t, node)

	for i := 0; i < 5; i++ {
		s.fetchBlockTemplate()
	}
	if got := node.count("eth_getWork"); got != 5 {
		t.Fatalf("eth_getWork asked %d times, want 5", got)
	}
	if got := node.count("eth_getBlockByNumber(pending)"); got != 1 {
		t.Fatalf("the pending block was asked %d times for one piece of work, want 1", got)
	}
	tpl := s.currentBlockTemplate()
	if tpl == nil || tpl.Header != headerA {
		t.Fatalf("template %+v, want the header of the work", tpl)
	}
	// the height of the work, not of the pending block read after it (0x10)
	if tpl.Height != 0x11 {
		t.Fatalf("height %d, want 17 from the work", tpl.Height)
	}
	if tpl.Difficulty.Int64() != 1000 {
		t.Fatalf("difficulty %v, want the pending block's 1000", tpl.Difficulty)
	}

	// new work: the pending block is read once more
	node.setWork(headerB, seed, target, "0x12")
	s.fetchBlockTemplate()
	s.fetchBlockTemplate()
	if got := node.count("eth_getBlockByNumber(pending)"); got != 2 {
		t.Fatalf("the pending block was asked %d times for two pieces of work, want 2", got)
	}
	tpl = s.currentBlockTemplate()
	if tpl.Header != headerB || tpl.Height != 0x12 {
		t.Fatalf("template %s at %d, want header B at 18", tpl.Header, tpl.Height)
	}
	// the previous header is kept in the backlog for shares that are still on their way
	if pair, ok := tpl.headers[headerA]; !ok || pair.height != 0x11 {
		t.Fatalf("backlog %+v, want header A at 17", tpl.headers)
	}
}

func TestFetchBlockTemplateWithoutTheNumberInTheWork(t *testing.T) {
	node := &fakeNode{calls: map[string]int{}}
	node.setWork(headerA, seed, target)
	s := testProxy(t, node)
	s.fetchBlockTemplate()
	if tpl := s.currentBlockTemplate(); tpl == nil || tpl.Height != 0x10 {
		t.Fatalf("template %+v, want the height of the pending block", tpl)
	}
}

func TestFetchBlockTemplateKeepsTheTemplateWhenTheWorkIsMalformed(t *testing.T) {
	node := &fakeNode{calls: map[string]int{}}
	node.setWork(headerA, seed, target, "0x11")
	s := testProxy(t, node)
	s.fetchBlockTemplate()
	node.setWork(headerB)
	s.fetchBlockTemplate()
	if tpl := s.currentBlockTemplate(); tpl.Header != headerA {
		t.Fatalf("header %s, want the previous work kept", tpl.Header)
	}
	if got := node.count("eth_getBlockByNumber(pending)"); got != 1 {
		t.Fatalf("the pending block was asked %d times, want 1", got)
	}
}

// Two refreshes at once, the timer's and the one after a found block: the one that asked the node
// first must not store its older work over the newer one, and the older work stays in the backlog.
func TestFetchBlockTemplateRefreshesOneAtATime(t *testing.T) {
	node := &fakeNode{calls: map[string]int{}, release: make(chan struct{}), holdWork: 1}
	node.setWork(headerA, seed, target, "0x11")
	s := testProxy(t, node)

	first := make(chan struct{})
	go func() {
		s.fetchBlockTemplate()
		close(first)
	}()
	// the first refresh has asked for work, and its answer (work A) is on its way
	for deadline := time.Now().Add(5 * time.Second); node.count("eth_getWork") < 1; {
		if time.Now().After(deadline) {
			t.Fatal("the first refresh did not ask the node for work")
		}
		time.Sleep(time.Millisecond)
	}
	node.setWork(headerB, seed, target, "0x12")
	second := make(chan struct{})
	go func() {
		s.fetchBlockTemplate()
		close(second)
	}()
	// time for the second refresh to get ahead, if nothing keeps it back
	time.Sleep(200 * time.Millisecond)
	if got := node.count("eth_getWork"); got != 1 {
		t.Errorf("eth_getWork asked %d times while the first refresh was still running, want 1", got)
	}
	close(node.release)
	<-first
	<-second

	tpl := s.currentBlockTemplate()
	if tpl == nil || tpl.Header != headerB || tpl.Height != 0x12 {
		t.Fatalf("template %+v, want the newer work (header B at 18)", tpl)
	}
	if pair, ok := tpl.headers[headerA]; !ok || pair.height != 0x11 {
		t.Fatalf("backlog %+v, want header A at 17 kept for shares still on their way", tpl.headers)
	}
}

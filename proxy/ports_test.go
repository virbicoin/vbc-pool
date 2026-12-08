package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/virbicoin/vbc-pool/policy"
	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/util"
)

func TestMiningPortsOfAConfigWithoutPorts(t *testing.T) {
	p := Proxy{
		Listen:     "0.0.0.0:8882",
		Difficulty: 2000000000,
		Stratum:    Stratum{Enabled: true, Listen: "0.0.0.0:8002"},
	}
	got, err := p.MiningPorts()
	want := []Port{{Difficulty: 2000000000, Stratum: "0.0.0.0:8002", Http: "0.0.0.0:8882"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}

	p.Stratum.Enabled = false
	got, err = p.MiningPorts()
	want = []Port{{Difficulty: 2000000000, Http: "0.0.0.0:8882"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("with stratum off: got %+v, %v; want %+v", got, err, want)
	}
}

func TestMiningPortsFromAConfigFile(t *testing.T) {
	var cfg Config
	err := json.Unmarshal([]byte(`{"proxy": {
		"stratum": {"enabled": true, "timeout": "120s", "maxConn": 8192},
		"ports": [
			{"difficulty": 2000000000, "stratum": "0.0.0.0:8002", "http": "0.0.0.0:8882"},
			{"difficulty": 44000000000, "stratum": "0.0.0.0:8004"},
			{"difficulty": 99000000000, "http": "0.0.0.0:8889"}
		]}}`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := cfg.Proxy.MiningPorts()
	want := []Port{
		{Difficulty: 2000000000, Stratum: "0.0.0.0:8002", Http: "0.0.0.0:8882"},
		{Difficulty: 44000000000, Stratum: "0.0.0.0:8004"},
		{Difficulty: 99000000000, Http: "0.0.0.0:8889"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

func TestMiningPortsRefusesAnUnclearConfig(t *testing.T) {
	stratumOn := Stratum{Enabled: true, Timeout: "120s", MaxConn: 8192}
	one := []Port{{Difficulty: 2000000000, Stratum: "0.0.0.0:8002"}}
	cases := map[string]Proxy{
		"ports and listen":            {Listen: "0.0.0.0:8882", Stratum: stratumOn, Ports: one},
		"ports and difficulty":        {Difficulty: 2000000000, Stratum: stratumOn, Ports: one},
		"ports and stratum.listen":    {Stratum: Stratum{Enabled: true, Listen: "0.0.0.0:8002"}, Ports: one},
		"a port without difficulty":   {Stratum: stratumOn, Ports: []Port{{Stratum: "0.0.0.0:8002"}}},
		"a port that listens nowhere": {Stratum: stratumOn, Ports: []Port{{Difficulty: 1}}},
		"stratum turned off":          {Ports: one},
		"one port without difficulty": {Listen: "0.0.0.0:8882", Stratum: Stratum{Enabled: true, Listen: "0.0.0.0:8002"}},
	}
	for name, p := range cases {
		if got, err := p.MiningPorts(); err == nil {
			t.Errorf("%s: accepted as %+v", name, got)
		}
	}
}

// A share of mainnet block 30000 as a miner submits it. Its hash meets the block's difficulty
// (891174531932), and not math.MaxInt64. Block 30000 rather than 29999: TestEthashCacheReuse leaves
// epoch 0 out of the cache, and building it for every check is slow under the race detector.
func mainnetShare() []string {
	b := mainnetBlocks[1]
	return []string{fmt.Sprintf("0x%016x", b.nonce), b.hashNoNonce.Hex(), b.mixDigest.Hex()}
}

const testLogin = "0x1111111111111111111111111111111111111111"

// testPortsProxy is a proxy with two ports and the work of mainnet block 30000 to give out; the
// work's block difficulty is out of reach, so a share never counts as a block. It records shares in
// the Redis on 127.0.0.1:6379, as the storage tests do, under a prefix of its own that it clears.
func testPortsProxy(t *testing.T) (s *ProxyServer, low, high *port, prefix string) {
	s, low, high, prefix = testPortsProxyWithoutWork(t)
	b := mainnetBlocks[1]
	s.blockTemplate.Store(&BlockTemplate{
		Header:               b.hashNoNonce.Hex(),
		Seed:                 seed,
		Height:               b.number,
		Difficulty:           b.difficulty,
		GetPendingBlockCache: &rpc.GetBlockReplyPart{Number: "0x7530", Difficulty: "0xcf7e24335c"},
		headers: map[string]heightDiffPair{
			b.hashNoNonce.Hex(): {diff: new(big.Int).Lsh(big.NewInt(1), 200), height: b.number},
		},
	})
	return s, low, high, prefix
}

// testPortsProxyWithoutWork is testPortsProxy before any work has come from the node.
func testPortsProxyWithoutWork(t *testing.T) (s *ProxyServer, low, high *port, prefix string) {
	prefix = fmt.Sprintf("proxytest%d", time.Now().UnixNano())
	backend := storage.NewRedisClient(&storage.Config{Endpoint: "127.0.0.1:6379"}, prefix)
	if _, err := backend.Check(); err != nil {
		t.Fatalf("these tests need a Redis on 127.0.0.1:6379: %v", err)
	}
	t.Cleanup(func() {
		c := backend.Client()
		if keys, _ := c.Keys(context.Background(), prefix+":*").Result(); len(keys) > 0 {
			c.Del(context.Background(), keys...)
		}
	})

	low = newPort(Port{Difficulty: 1000000})
	high = newPort(Port{Difficulty: math.MaxInt64})
	s = &ProxyServer{
		config: &Config{Proxy: Proxy{LimitHeadersSize: 1024, LimitBodySize: 256, Stratum: Stratum{MaxConn: 8}}},
		// banning off and its thresholds as in production, so one bad share does not shut a miner out
		policy: policy.Start(&policy.Config{
			Workers: 1, ResetInterval: "60m", RefreshInterval: "60m", Limits: policy.Limits{Grace: "5m"},
			Banning: policy.Banning{InvalidPercent: 30, CheckThreshold: 30, MalformedLimit: 5},
		}, backend),
		backend:            backend,
		ports:              []*port{low, high},
		sessions:           make(map[*Session]struct{}),
		timeout:            time.Minute,
		hashrateExpiration: time.Hour,
	}
	return s, low, high, prefix
}

type stratumClient struct {
	conn net.Conn
	r    *bufio.Reader
}

// dialStratum opens the stratum port p on a free local port and connects to it.
func dialStratum(t *testing.T, s *ProxyServer, p *port) *stratumClient {
	l, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	go s.serveTCP(l, p)
	t.Cleanup(func() { l.Close() })
	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(90 * time.Second))
	return &stratumClient{conn: conn, r: bufio.NewReader(conn)}
}

// call sends one request and reads the next message.
func (c *stratumClient) call(t *testing.T, method string, params ...string) JSONRpcResp {
	t.Helper()
	req, _ := json.Marshal(map[string]interface{}{"id": 1, "method": method, "params": params})
	if _, err := c.conn.Write(append(req, '\n')); err != nil {
		t.Fatal(err)
	}
	return c.read(t)
}

func (c *stratumClient) read(t *testing.T) JSONRpcResp {
	t.Helper()
	line, err := c.r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("reading from the proxy: %v", err)
	}
	var resp JSONRpcResp
	if err := json.Unmarshal(line, &resp); err != nil {
		t.Fatalf("reply %q: %v", line, err)
	}
	return resp
}

// shareTarget is the share target in a job: the third item of the work.
func shareTarget(t *testing.T, resp JSONRpcResp) string {
	t.Helper()
	work, ok := resp.Result.([]interface{})
	if !ok || len(work) != 3 {
		t.Fatalf("work %+v (error %v), want header, seed and target", resp.Result, resp.Error)
	}
	return work[2].(string)
}

func TestStratumPortsGiveTheirOwnShareTarget(t *testing.T) {
	s, low, high, _ := testPortsProxy(t)
	if low.target == high.target {
		t.Fatal("the two test ports have the same target")
	}
	clients := map[*port]*stratumClient{}
	for _, p := range []*port{low, high} {
		c := dialStratum(t, s, p)
		clients[p] = c
		if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
			t.Fatalf("login: %+v", resp)
		}
		if got := shareTarget(t, c.call(t, "eth_getWork")); got != p.target {
			t.Errorf("difficulty %d: work with target %s, want %s", p.Difficulty, got, p.target)
		}
	}

	// a new job reaches both ports at once, each with its own target
	s.broadcastNewJobs()
	for p, c := range clients {
		if got := shareTarget(t, c.read(t)); got != p.target {
			t.Errorf("difficulty %d: new job with target %s, want %s", p.Difficulty, got, p.target)
		}
	}
}

// The same share is valid on the low port and credited with its difficulty, and below the high
// port's difficulty, where it is turned down and credits nothing.
func TestStratumPortsCheckAndCreditSharesAtTheirOwnDifficulty(t *testing.T) {
	s, low, high, prefix := testPortsProxy(t)
	roundShares := func() int64 {
		n, err := s.backend.Client().HGet(context.Background(), prefix+":stats", "roundShares").Int64()
		if err != nil && err != redis.Nil {
			t.Fatal(err)
		}
		return n
	}
	for _, step := range []struct {
		p      *port
		valid  bool
		credit int64
	}{
		{high, false, 0},
		{low, true, low.Difficulty},
	} {
		c := dialStratum(t, s, step.p)
		if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
			t.Fatalf("login: %+v", resp)
		}
		if resp := c.call(t, "eth_submitWork", mainnetShare()...); resp.Result != step.valid || resp.Error != nil {
			t.Errorf("difficulty %d: share answered %+v, want %v", step.p.Difficulty, resp, step.valid)
		}
		if got := roundShares(); got != step.credit {
			t.Errorf("difficulty %d: round shares %d, want %d", step.p.Difficulty, got, step.credit)
		}
	}
}

// post sends one request to the HTTP mining port p.
func post(t *testing.T, s *ProxyServer, p *port, body string) JSONRpcResp {
	t.Helper()
	w := httptest.NewRecorder()
	s.httpServer(p).Handler.ServeHTTP(w, httptest.NewRequest("POST", "/"+testLogin, strings.NewReader(body)))
	var resp JSONRpcResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("reply %q (status %d): %v", w.Body.String(), w.Code, err)
	}
	return resp
}

const (
	getWorkBody         = `{"jsonrpc":"2.0","id":1,"method":"eth_getWork","params":[]}`
	getPendingBlockBody = `{"jsonrpc":"2.0","id":2,"method":"eth_getBlockByNumber","params":["pending",false]}`
)

func TestHTTPPortsGiveTheirOwnShareTargetAndDifficulty(t *testing.T) {
	s, low, high, _ := testPortsProxy(t)
	for _, p := range []*port{low, high} {
		resp := post(t, s, p, getWorkBody)
		if got := shareTarget(t, resp); got != p.target {
			t.Errorf("difficulty %d: work with target %s, want %s", p.Difficulty, got, p.target)
		}
		resp = post(t, s, p, getPendingBlockBody)
		block, _ := resp.Result.(map[string]interface{})
		if block["difficulty"] != util.ToHex(p.Difficulty) || block["number"] != "0x7530" {
			t.Errorf("difficulty %d: pending block %+v, want its difficulty %s", p.Difficulty, resp.Result, util.ToHex(p.Difficulty))
		}
	}
	// the block itself keeps the node's difficulty
	if got := s.currentBlockTemplate().GetPendingBlockCache.Difficulty; got != "0xcf7e24335c" {
		t.Errorf("the cached pending block now says %s", got)
	}
}

func TestShareDifficultyIsThePortsOrTheBlocksWhenLower(t *testing.T) {
	p := newPort(Port{Difficulty: 44000000000})
	for _, c := range []struct {
		block *big.Int
		want  int64
	}{
		{big.NewInt(16000000000), 16000000000},              // below the port's: the block's
		{big.NewInt(44000000000), 44000000000},              // the same
		{big.NewInt(99000000000), 44000000000},              // above: the port's
		{new(big.Int).Lsh(big.NewInt(1), 200), 44000000000}, // above any int64
		{big.NewInt(0), 44000000000},                        // no difficulty: the port's
		{nil, 44000000000},
	} {
		if got := p.shareDifficulty(c.block); got != c.want {
			t.Errorf("block difficulty %v: share difficulty %d, want %d", c.block, got, c.want)
		}
	}
}

// testCappedProxy is testPortsProxy with the work at the real difficulty of mainnet block 30000,
// which is above the low port's difficulty and below the high port's, given out by a node that
// takes the blocks the proxy submits.
func testCappedProxy(t *testing.T) (s *ProxyServer, low, high *port, node *fakeNode, prefix string) {
	s, low, high, prefix = testPortsProxy(t)
	b := mainnetBlocks[1]
	if low.Difficulty >= b.difficulty.Int64() || high.Difficulty <= b.difficulty.Int64() {
		t.Fatal("the block's difficulty is not between the ports'")
	}
	tpl := *s.currentBlockTemplate()

	// The node holds the same work: a block found is followed by a read of the work, which finds
	// nothing new, so no new job comes between a share and its answer.
	node = &fakeNode{calls: map[string]int{}}
	node.setWork(tpl.Header, tpl.Seed, util.GetTargetHex(b.difficulty.Int64()), "0x7530")
	server := httptest.NewServer(node)
	t.Cleanup(server.Close)
	upstream := rpc.NewRPCClient("node", server.URL, "5s")
	s.upstreams = []*rpc.RPCClient{upstream}

	tpl.headers = map[string]heightDiffPair{tpl.Header: {diff: b.difficulty, height: b.number, upstream: upstream}}
	s.blockTemplate.Store(&tpl)
	return s, low, high, node, prefix
}

// A port whose difficulty is above the block's gives the block's share target and difficulty with
// the work, over stratum and HTTP; a port below keeps its own.
func TestAPortAboveTheBlockDifficultyGivesTheBlockTarget(t *testing.T) {
	s, low, high, _, _ := testCappedProxy(t)
	want := map[*port]int64{low: low.Difficulty, high: mainnetBlocks[1].difficulty.Int64()}

	clients := map[*port]*stratumClient{}
	for _, p := range []*port{low, high} {
		c := dialStratum(t, s, p)
		clients[p] = c
		if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
			t.Fatalf("login: %+v", resp)
		}
		if got := shareTarget(t, c.call(t, "eth_getWork")); got != util.GetTargetHex(want[p]) {
			t.Errorf("port difficulty %d: work with target %s, want the one of %d", p.Difficulty, got, want[p])
		}
	}
	s.broadcastNewJobs()
	for p, c := range clients {
		if got := shareTarget(t, c.read(t)); got != util.GetTargetHex(want[p]) {
			t.Errorf("port difficulty %d: new job with target %s, want the one of %d", p.Difficulty, got, want[p])
		}
	}

	for _, p := range []*port{low, high} {
		if got := shareTarget(t, post(t, s, p, getWorkBody)); got != util.GetTargetHex(want[p]) {
			t.Errorf("port difficulty %d: HTTP work with target %s, want the one of %d", p.Difficulty, got, want[p])
		}
		block, _ := post(t, s, p, getPendingBlockBody).Result.(map[string]interface{})
		if block["difficulty"] != util.ToHex(want[p]) {
			t.Errorf("port difficulty %d: pending block with difficulty %v, want %s", p.Difficulty, block["difficulty"], util.ToHex(want[p]))
		}
	}
}

// A share that solves the block on a port whose difficulty is above the block's is a block: it goes
// to the node, is answered as valid, and is credited with the block's difficulty. It used to fall
// short of the port's difficulty and be turned down (and a miner given the port's target would not
// have sent it).
func TestABlockSolvedOnAPortAboveTheBlockDifficultyGoesToTheNode(t *testing.T) {
	s, _, high, node, prefix := testCappedProxy(t)
	b := mainnetBlocks[1]
	c := dialStratum(t, s, high)
	if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
		t.Fatalf("login: %+v", resp)
	}
	if resp := c.call(t, "eth_submitWork", mainnetShare()...); resp.Result != true || resp.Error != nil {
		t.Fatalf("the block's solution answered %+v, want true", resp)
	}
	if got := node.count("eth_submitWork"); got != 1 {
		t.Fatalf("the node was sent %d blocks, want 1", got)
	}
	// the block candidate ends with the block's difficulty and the round's shares: this one share,
	// at the block's difficulty
	cands, err := s.backend.Client().ZRangeWithScores(context.Background(), prefix+":blocks:candidates", 0, -1).Result()
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(":%d:%d", b.difficulty, b.difficulty)
	if len(cands) != 1 || cands[0].Score != float64(b.number) || !strings.HasSuffix(fmt.Sprint(cands[0].Member), want) {
		t.Fatalf("block candidates %+v, want one at height %d ending with %s", cands, b.number, want)
	}
}

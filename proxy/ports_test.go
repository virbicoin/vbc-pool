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

func TestHTTPPortsGiveTheirOwnShareTargetAndDifficulty(t *testing.T) {
	s, low, high, _ := testPortsProxy(t)
	post := func(p *port, body string) JSONRpcResp {
		w := httptest.NewRecorder()
		s.httpServer(p).Handler.ServeHTTP(w, httptest.NewRequest("POST", "/"+testLogin, strings.NewReader(body)))
		var resp JSONRpcResp
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("reply %q (status %d): %v", w.Body.String(), w.Code, err)
		}
		return resp
	}
	for _, p := range []*port{low, high} {
		resp := post(p, `{"jsonrpc":"2.0","id":1,"method":"eth_getWork","params":[]}`)
		if got := shareTarget(t, resp); got != p.target {
			t.Errorf("difficulty %d: work with target %s, want %s", p.Difficulty, got, p.target)
		}
		resp = post(p, `{"jsonrpc":"2.0","id":2,"method":"eth_getBlockByNumber","params":["pending",false]}`)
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

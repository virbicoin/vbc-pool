package api

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/virbicoin/vbc-pool/storage"
)

const testRedis = "127.0.0.1:6379"

// faucetBackend connects to the test Redis and clears the faucet's keys
// before and after the test.
func faucetBackend(t *testing.T) *storage.RedisClient {
	t.Helper()
	backend := storage.NewRedisClient(&storage.Config{Endpoint: testRedis}, "faucettest")
	if _, err := backend.Check(); err != nil {
		t.Fatalf("Redis is not reachable at %s (start it with `make redis-start`): %v", testRedis, err)
	}
	ctx := context.Background()
	clean := func() {
		backend.Client().Del(ctx, faucetTotalRequestsKey, faucetTotalSentKey, faucetUniqueAddressesKey)
	}
	clean()
	t.Cleanup(func() {
		clean()
		backend.Client().Close()
	})
	return backend
}

func TestFaucetStatsSurviveARestart(t *testing.T) {
	backend := faucetBackend(t)
	cfg := &FaucetConfig{Amount: 10}

	f := NewFaucetServer(cfg, backend)
	// More than an int64 holds: the total is stored as a decimal string.
	f.totalSent = new(big.Int).Lsh(big.NewInt(1), 70)
	f.saveStats("0xa")
	f.saveStats("0xb")
	f.saveStats("0xa")

	g := NewFaucetServer(cfg, backend)
	g.loadStats()
	if g.totalRequests != 3 {
		t.Errorf("Requests after a restart = %d, want 3", g.totalRequests)
	}
	if g.totalSent.Cmp(f.totalSent) != 0 {
		t.Errorf("Total sent after a restart = %s, want %s", g.totalSent, f.totalSent)
	}
	if len(g.uniqueAddresses) != 2 || !g.uniqueAddresses["0xa"] || !g.uniqueAddresses["0xb"] {
		t.Errorf("Addresses after a restart = %v, want 0xa and 0xb", g.uniqueAddresses)
	}
}

func TestFaucetCorrectsANegativeTotal(t *testing.T) {
	backend := faucetBackend(t)
	ctx := context.Background()
	backend.Client().Set(ctx, faucetTotalRequestsKey, "3", 0)
	backend.Client().Set(ctx, faucetTotalSentKey, "-5", 0)

	f := NewFaucetServer(&FaucetConfig{Amount: 10}, backend)
	f.loadStats()
	if f.totalSent.Cmp(big.NewInt(30)) != 0 {
		t.Errorf("Total sent = %s, want 30 (3 requests of 10)", f.totalSent)
	}
	if v := backend.Client().Get(ctx, faucetTotalSentKey).Val(); v != "30" {
		t.Errorf("Stored total = %q, want 30", v)
	}
}

// fakeNode answers eth_sendTransaction like a node and counts the requests it got.
type fakeNode struct {
	asked  atomic.Int32
	refuse atomic.Bool   // answer with a JSON-RPC error
	hold   chan struct{} // when set, each request waits until it is closed
}

func (n *fakeNode) url(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := n.asked.Add(1)
		if n.hold != nil {
			<-n.hold
		}
		w.Header().Set("Content-Type", "application/json")
		if n.refuse.Load() {
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":0,"error":{"code":-32000,"message":"insufficient funds for transfer"}}`)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":0,"result":"0x%064x"}`, count)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// testFaucet is an enabled faucet behind a proxy that sends through node; change adjusts its config.
func testFaucet(t *testing.T, node string, change func(*FaucetConfig)) *FaucetServer {
	t.Helper()
	cfg := &FaucetConfig{
		Enabled: true, Amount: 1e16, CooldownMinutes: 1440, MaxDailyPerIP: 10, MaxDailyTotal: 100,
		Address: "0x0000000000000000000000000000000000000001", Daemon: node, Timeout: "2s",
		Gas: "21000", GasPrice: "1", TrustProxy: true,
	}
	if change != nil {
		change(cfg)
	}
	return NewFaucetServer(cfg, nil)
}

// ask requests coins for the n-th test address; headers are name, value pairs. It returns the status.
func ask(f *FaucetServer, n int, headers ...string) int {
	return askWith(f, fmt.Sprintf(`{"address":"0x%040x"}`, n), headers...)
}

// askWith posts body as JSON (unless the headers set another Content-Type) and returns the status.
func askWith(f *FaucetServer, body string, headers ...string) int {
	r := httptest.NewRequest("POST", "/api/faucet", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.HandleRequest(w, r)
	return w.Code
}

func TestFaucetCountsByXRealIPOnly(t *testing.T) {
	node := &fakeNode{}
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.MaxDailyPerIP = 2 })
	// The body's ip and X-Forwarded-For are the client's own words: new values must not open new places.
	for n, want := range []int{200, 200, 429} {
		body := fmt.Sprintf(`{"address":"0x%040x","ip":"198.51.100.%d"}`, n+1, n+1)
		got := askWith(f, body, "X-Real-IP", "203.0.113.7", "X-Forwarded-For", fmt.Sprintf("198.51.100.%d", n+1))
		if got != want {
			t.Errorf("request %d from 203.0.113.7 = %d, want %d", n+1, got, want)
		}
	}
	if got := ask(f, 9, "X-Real-IP", "203.0.113.8"); got != 200 {
		t.Errorf("another client's request = %d, want 200", got)
	}
	if got := node.asked.Load(); got != 3 {
		t.Errorf("the node was asked %d times, want 3", got)
	}
}

func TestFaucetCountsIPv6PerSlash64(t *testing.T) {
	node := &fakeNode{}
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.MaxDailyPerIP = 1 })
	for n, c := range []struct {
		ip   string
		want int
	}{
		{"2001:db8:1:2::1", 200},
		{"2001:db8:1:2:ffff::9", 429}, // the same /64
		{"2001:db8:1:3::1", 200},
		{"::ffff:192.0.2.5", 200}, // an IPv4 address written as IPv6 ...
		{"192.0.2.5", 429},        // ... is the same client
	} {
		if got := ask(f, n+1, "X-Real-IP", c.ip); got != c.want {
			t.Errorf("request from %s = %d, want %d", c.ip, got, c.want)
		}
	}
}

func TestFaucetIgnoresHeadersWithoutTrustProxy(t *testing.T) {
	node := &fakeNode{}
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.MaxDailyPerIP = 1; c.TrustProxy = false })
	// httptest's requests all come from the same connection address
	if got := ask(f, 1, "X-Real-IP", "203.0.113.1"); got != 200 {
		t.Fatalf("first request = %d, want 200", got)
	}
	if got := ask(f, 2, "X-Real-IP", "203.0.113.2"); got != 429 {
		t.Errorf("second request from the same connection = %d, want 429", got)
	}
}

func TestFaucetReservesBeforeSending(t *testing.T) {
	node := &fakeNode{hold: make(chan struct{})}
	f := testFaucet(t, node.url(t), nil)
	released := false
	release := func() {
		if !released {
			released = true
			close(node.hold)
		}
	}
	defer release()

	// Five clients ask for the same address at once: one request goes to the node,
	// the other four are refused while it is still waiting there.
	codes := make(chan int, 5)
	for i := 1; i <= 5; i++ {
		go func(i int) { codes <- ask(f, 1, "X-Real-IP", fmt.Sprintf("203.0.113.%d", i)) }(i)
	}
	for i := 0; i < 4; i++ {
		select {
		case code := <-codes:
			if code != 429 {
				t.Errorf("a request answered %d while the first was waiting, want 429", code)
			}
		case <-time.After(5 * time.Second):
			release()
			t.Fatalf("only %d other requests were refused; the rest reached the node (asked %d times)", i, node.asked.Load())
		}
	}
	release()
	if code := <-codes; code != 200 {
		t.Errorf("the first request = %d, want 200", code)
	}
	if got := node.asked.Load(); got != 1 {
		t.Errorf("the node was asked %d times, want 1", got)
	}
}

func TestFaucetStopsAtTheDailyTotal(t *testing.T) {
	node := &fakeNode{}
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.MaxDailyTotal = 2 })
	for n, want := range []int{200, 200, 503} {
		if got := ask(f, n+1, "X-Real-IP", fmt.Sprintf("203.0.113.%d", n+1)); got != want {
			t.Errorf("request %d = %d, want %d", n+1, got, want)
		}
	}
}

func TestFaucetCountsStartAgainEachDay(t *testing.T) {
	f := testFaucet(t, "http://127.0.0.1:1", func(c *FaucetConfig) {
		c.MaxDailyPerIP, c.MaxDailyTotal, c.CooldownMinutes = 1, 1, 60
	})
	midnight := int64(1_765_497_600) // a UTC midnight
	if _, _, refusal := f.reserve("203.0.113.1", "0xa", midnight+100); refusal != nil {
		t.Fatalf("first request refused: %s", refusal.Error)
	}
	if _, status, _ := f.reserve("203.0.113.1", "0xb", midnight+200); status != http.StatusTooManyRequests {
		t.Errorf("second request from the IP = %d, want 429", status)
	}
	if _, status, _ := f.reserve("203.0.113.2", "0xc", midnight+300); status != http.StatusServiceUnavailable {
		t.Errorf("request past the day's total = %d, want 503", status)
	}
	if _, _, refusal := f.reserve("203.0.113.1", "0xb", midnight+86400); refusal != nil {
		t.Errorf("request on the next day refused: %s", refusal.Error)
	}
}

func TestFaucetGivesThePlaceBackWhenTheNodeRefuses(t *testing.T) {
	node := &fakeNode{}
	node.refuse.Store(true)
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.MaxDailyPerIP, c.MaxDailyTotal = 1, 1 })
	if got := ask(f, 1, "X-Real-IP", "203.0.113.1"); got != 500 {
		t.Fatalf("request while the node refuses = %d, want 500", got)
	}
	node.refuse.Store(false)
	// Nothing was sent, so the client, the address and the day's total are free again.
	if got := ask(f, 1, "X-Real-IP", "203.0.113.1"); got != 200 {
		t.Errorf("the same request after the node recovered = %d, want 200", got)
	}
}

func TestFaucetGivesThePlaceBackWhenTheNodeIsDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	down := srv.URL
	srv.Close() // nothing listens there any more
	f := testFaucet(t, down, func(c *FaucetConfig) { c.MaxDailyPerIP = 1 })
	if got := ask(f, 1, "X-Real-IP", "203.0.113.1"); got != 500 {
		t.Fatalf("request while the node is down = %d, want 500", got)
	}
	f.limitsMu.Lock()
	defer f.limitsMu.Unlock()
	if ip, total, cooldown := f.ipRequests["203.0.113.1"], f.dayTotal, f.addrCooldowns[fmt.Sprintf("0x%040x", 1)]; ip != 0 || total != 0 || cooldown != 0 {
		t.Errorf("a send that never left kept its place: IP count %d, total %d, cooldown %d", ip, total, cooldown)
	}
}

func TestFaucetKeepsThePlaceWhenTheSendTimesOut(t *testing.T) {
	node := &fakeNode{hold: make(chan struct{})}
	defer close(node.hold)
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.Timeout = "200ms" })
	if got := ask(f, 1, "X-Real-IP", "203.0.113.1"); got != 500 {
		t.Fatalf("request that timed out = %d, want 500", got)
	}
	// The node may still send that transaction: the address waits for its cooldown.
	if got := ask(f, 1, "X-Real-IP", "203.0.113.2"); got != 429 {
		t.Errorf("the same address again = %d, want 429", got)
	}
}

func TestFaucetRefusesOtherSites(t *testing.T) {
	node := &fakeNode{}
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) {
		c.AllowedOrigins = []string{"https://*.example.com", "https://faucet.test"}
	})
	for n, c := range []struct {
		headers []string
		want    int
	}{
		{[]string{"Origin", "https://pool.example.com"}, 200},
		{[]string{"Origin", "https://faucet.test"}, 200},
		{nil, 200}, // not a browser
		{[]string{"Origin", "https://evil.test"}, 403},
		{[]string{"Origin", "https://example.com.evil.test"}, 403},
		{[]string{"Origin", "http://pool.example.com"}, 403},
		{[]string{"Origin", "https://.example.com"}, 403},
		{[]string{"Origin", "null"}, 403},
		{[]string{"Origin", "https://pool.example.com", "Content-Type", "text/plain"}, 415},
	} {
		headers := append([]string{"X-Real-IP", fmt.Sprintf("203.0.113.%d", n+1)}, c.headers...)
		if got := ask(f, n+1, headers...); got != c.want {
			t.Errorf("request with %v = %d, want %d", c.headers, got, c.want)
		}
	}

	// Without allowedOrigins, the browser's Sec-Fetch-Site tells another site's page apart.
	g := testFaucet(t, node.url(t), nil)
	if got := ask(g, 20, "X-Real-IP", "203.0.113.20", "Sec-Fetch-Site", "cross-site"); got != 403 {
		t.Errorf("cross-site request = %d, want 403", got)
	}
	if got := ask(g, 21, "X-Real-IP", "203.0.113.21", "Sec-Fetch-Site", "same-origin"); got != 200 {
		t.Errorf("same-origin request = %d, want 200", got)
	}
}

func TestFaucetCORSMatchesWildcardOrigins(t *testing.T) {
	f := testFaucet(t, "http://127.0.0.1:1", func(c *FaucetConfig) { c.AllowedOrigins = []string{"https://*.example.com"} })
	for origin, want := range map[string]string{
		"https://pool.example.com": "https://pool.example.com",
		"https://evil.test":        "",
	} {
		r := httptest.NewRequest("OPTIONS", "/api/faucet", nil)
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		f.HandleRequest(w, r)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("Access-Control-Allow-Origin for %s = %q, want %q", origin, got, want)
		}
		if got := w.Header().Get("Vary"); got != "Origin" {
			t.Errorf("Vary for %s = %q, want Origin", origin, got)
		}
	}
}

func TestFaucetStaysOffWithoutLimits(t *testing.T) {
	node := &fakeNode{}
	f := testFaucet(t, node.url(t), func(c *FaucetConfig) { c.MaxDailyTotal = 0 })
	if got := ask(f, 1, "X-Real-IP", "203.0.113.1"); got != 503 {
		t.Errorf("request to a faucet without a daily total = %d, want 503", got)
	}
	if node.asked.Load() != 0 {
		t.Error("the node was asked to send")
	}
}

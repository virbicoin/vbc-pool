package storage

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestMapAddr(t *testing.T) {
	addressMap := map[string]string{"10.0.0.5": "203.0.113.5", "fd00::5": "2001:db8::5"}
	for in, want := range map[string]string{
		"10.0.0.5:6379":   "203.0.113.5:6379",
		"[fd00::5]:26379": "[2001:db8::5]:26379",
		"10.0.0.6:6379":   "10.0.0.6:6379", // not listed: as reported
		"no-port":         "no-port",
	} {
		if got := mapAddr(in, addressMap); got != want {
			t.Errorf("mapAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

// The Redis servers of these tests listen on 127.0.0.1 and 127.0.0.2.
// Sentinel knows them only as 127.0.0.2 ("private"); the pool maps that to
// 127.0.0.1, as a pool host maps the private addresses of Redis hosts that
// replicate over their own network.
const (
	testPrivate      = "127.0.0.2"
	testPublic       = "127.0.0.1"
	testRedisPass    = "vbc-pool-test-redis"
	testSentinelPass = "vbc-pool-test-sentinel"
	testMasterName   = "vbcpooltest"
)

// needRedisServer skips a test without a redis-server binary, except in CI,
// which installs one for these tests and must not pass them by skipping.
func needRedisServer(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("redis-server"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("no redis-server installed; CI installs it for these tests")
		}
		t.Skip("no redis-server installed")
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", testPublic+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func testAddr(port int) string {
	return net.JoinHostPort(testPublic, strconv.Itoa(port))
}

// startRedis runs redis-server (or a Sentinel) with lines as its
// configuration, until the test ends.
func startRedis(t *testing.T, dir, name string, lines []string, sentinel bool) {
	t.Helper()
	conf := filepath.Join(dir, name+".conf")
	if err := os.WriteFile(conf, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{conf}
	if sentinel {
		args = append(args, "--sentinel")
	}
	cmd := exec.Command("redis-server", args...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

func serverLines(dir string, port int) []string {
	return []string{
		fmt.Sprintf("port %d", port),
		fmt.Sprintf("bind %s %s", testPublic, testPrivate),
		"protected-mode no",
		`save ""`,
		"appendonly no",
		"dir " + dir,
	}
}

func waitUntil(t *testing.T, what string, check func() bool) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// withClient runs fn with a fresh client of the test's own on port.
func withClient[T any](port int, password string, fn func(c *redis.Client) T) T {
	c := redis.NewClient(&redis.Options{Addr: testAddr(port), Password: password, MaxRetries: -1})
	defer c.Close()
	return fn(c)
}

func role(port int, password string) string {
	return withClient(port, password, func(c *redis.Client) string {
		reply, err := c.Do(ctx, "ROLE").Slice()
		if err != nil || len(reply) == 0 {
			return ""
		}
		s, _ := reply[0].(string)
		return s
	})
}

// laddr is the address the pool's connection reached, as the server saw it.
func laddr(t *testing.T, client *redis.Client) string {
	t.Helper()
	info, err := client.Do(ctx, "CLIENT", "INFO").Text()
	if err != nil {
		t.Fatal(err)
	}
	for field := range strings.FieldsSeq(info) {
		if value, ok := strings.CutPrefix(field, "laddr="); ok {
			return value
		}
	}
	t.Fatalf("no laddr in %q", info)
	return ""
}

func TestSentinelFollowsFailover(t *testing.T) {
	needRedisServer(t)
	dir := t.TempDir()
	masterPort, replicaPort := freePort(t), freePort(t)
	sentinelPorts := []int{freePort(t), freePort(t)}

	// A master and its replica as Redis hosts run them under Sentinel: both
	// have the password and log in to each other with it.
	pair := []string{
		"requirepass " + testRedisPass,
		"masteruser default",
		"masterauth " + testRedisPass,
		"replica-announce-ip " + testPrivate,
	}
	startRedis(t, dir, "master", append(serverLines(dir, masterPort), pair...), false)
	startRedis(t, dir, "replica", append(append(serverLines(dir, replicaPort), pair...),
		fmt.Sprintf("replicaof %s %d", testPrivate, masterPort)), false)
	waitUntil(t, "the replica", func() bool { return role(replicaPort, testRedisPass) == "slave" })
	for _, port := range sentinelPorts {
		startRedis(t, dir, fmt.Sprintf("sentinel-%d", port), []string{
			fmt.Sprintf("port %d", port),
			"bind " + testPublic,
			"protected-mode no",
			"dir " + dir,
			"requirepass " + testSentinelPass,
			"sentinel sentinel-pass " + testSentinelPass,
			fmt.Sprintf("sentinel monitor %s %s %d 2", testMasterName, testPrivate, masterPort),
			fmt.Sprintf("sentinel auth-pass %s %s", testMasterName, testRedisPass),
			fmt.Sprintf("sentinel down-after-milliseconds %s 1000", testMasterName),
			fmt.Sprintf("sentinel failover-timeout %s 5000", testMasterName),
		}, true)
	}
	for _, port := range sentinelPorts {
		waitUntil(t, "a Sentinel that knows the replica and the other Sentinel", func() bool {
			s := redis.NewSentinelClient(&redis.Options{Addr: testAddr(port), Password: testSentinelPass})
			defer s.Close()
			replicas, err1 := s.Replicas(ctx, testMasterName).Result()
			peers, err2 := s.Sentinels(ctx, testMasterName).Result()
			return err1 == nil && err2 == nil && len(replicas) == 1 && len(peers) == 1
		})
	}

	backend := NewRedisClient(&Config{
		Endpoint: "unused:1",
		Password: testRedisPass,
		Sentinel: &SentinelConfig{
			Name:       testMasterName,
			Nodes:      []string{testAddr(sentinelPorts[0]), testAddr(sentinelPorts[1])},
			Password:   testSentinelPass,
			AddressMap: map[string]string{testPrivate: testPublic},
		},
	}, "sentineltest")
	defer backend.Client().Close()

	if err := backend.Client().Set(ctx, "sentineltest:k1", "v1", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if got, want := laddr(t, backend.Client()), testAddr(masterPort); got != want {
		t.Errorf("connected to %s, want the mapped %s", got, want)
	}

	sentinel := redis.NewSentinelClient(&redis.Options{Addr: testAddr(sentinelPorts[0]), Password: testSentinelPass})
	defer sentinel.Close()
	// It refuses with NOGOODSLAVE until it has asked the replica how it is.
	waitUntil(t, "a Sentinel that agrees to switch", func() bool {
		err := sentinel.Failover(ctx, testMasterName).Err()
		if err != nil && !strings.HasPrefix(err.Error(), "NOGOODSLAVE") {
			t.Fatal(err)
		}
		return err == nil
	})
	waitUntil(t, "the replica to become master", func() bool { return role(replicaPort, testRedisPass) == "master" })
	// A command may meet a connection that the switch closed (nothing is
	// sent twice); the pool then opens one to the new master.
	waitUntil(t, "a write on the new master", func() bool {
		if backend.Client().Set(ctx, "sentineltest:k2", "v2", 0).Err() != nil {
			return false
		}
		return withClient(replicaPort, testRedisPass, func(c *redis.Client) bool {
			return c.Get(ctx, "sentineltest:k2").Val() == "v2"
		})
	})
	if got, want := laddr(t, backend.Client()), testAddr(replicaPort); got != want {
		t.Errorf("after the failover connected to %s, want the mapped %s", got, want)
	}
}

// The password goes to the pool before the server gets it: go-redis logs in
// with HELLO 2 AUTH default <password>, which a Redis without a password
// accepts too, and open connections stay logged in when the server gets it.
func TestPasswordBeforeTheServerHasOne(t *testing.T) {
	needRedisServer(t)
	dir := t.TempDir()
	port := freePort(t)
	startRedis(t, dir, "open", serverLines(dir, port), false)
	waitUntil(t, "redis", func() bool { return role(port, "") == "master" })

	backend := NewRedisClient(&Config{Endpoint: testAddr(port), Password: testRedisPass}, "authtest")
	defer backend.Client().Close()
	if _, err := backend.Check(); err != nil {
		t.Fatalf("a password against a server without one: %v", err)
	}

	admin := redis.NewClient(&redis.Options{Addr: testAddr(port), PoolSize: 1})
	defer admin.Close()
	if err := admin.ConfigSet(ctx, "requirepass", testRedisPass).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Check(); err != nil {
		t.Fatalf("the open connection after the server got the password: %v", err)
	}
	if err := admin.ClientKillByFilter(ctx, "TYPE", "normal", "SKIPME", "yes").Err(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "a new connection with the password", func() bool {
		_, err := backend.Check()
		return err == nil
	})
	if err := withClient(port, "", func(c *redis.Client) error { return c.Ping(ctx).Err() }); err == nil ||
		!strings.Contains(err.Error(), "NOAUTH") {
		t.Errorf("a client without the password got %v, want NOAUTH", err)
	}
}

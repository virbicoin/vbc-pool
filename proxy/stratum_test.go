package proxy

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// sessionCount is the number of stratum sessions the proxy holds (they get new jobs).
func sessionCount(s *ProxyServer) int {
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	return len(s.sessions)
}

// loggedIn opens a stratum connection to p and logs in, as a miner does.
func loggedIn(t *testing.T, s *ProxyServer, p *port) *stratumClient {
	t.Helper()
	c := dialStratum(t, s, p)
	if resp := c.call(t, "eth_submitLogin", testLogin); resp.Result != true {
		t.Fatalf("login: %+v", resp)
	}
	if n := sessionCount(s); n != 1 {
		t.Fatalf("%d sessions after the login, want 1", n)
	}
	return c
}

// closedByProxy fails unless the proxy closes the client's connection within 5 seconds: a read
// then ends with EOF or a reset, not with the client's own deadline. It also waits that long for
// the proxy to drop the session.
func closedByProxy(t *testing.T, s *ProxyServer, c *stratumClient) {
	t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4096)
	for {
		_, err := c.r.Read(buf)
		if err == nil {
			continue // whatever the proxy sent before it closed
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("the proxy kept the connection open")
		}
		break
	}
	for deadline := time.Now().Add(5 * time.Second); sessionCount(s) != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions left, want 0", sessionCount(s))
		}
	}
}

// A miner that hangs up gets its side closed too. The proxy used to leave it in CLOSE-WAIT
// until the garbage collector ran (12-09: three on a pool host, from health checks every few
// seconds).
func TestStratumClosesTheConnectionWhenTheMinerHangsUp(t *testing.T) {
	s, low, _, _ := testPortsProxy(t)
	c := loggedIn(t, s, low)
	if err := c.conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	closedByProxy(t, s, c)
}

// A line longer than MaxReqSize ends the connection and the session. Before, the proxy stopped
// reading but kept both: the connection stayed open and the session kept getting new jobs.
func TestStratumClosesTheConnectionOfAFlood(t *testing.T) {
	s, low, _, _ := testPortsProxy(t)
	c := loggedIn(t, s, low)
	if _, err := c.conn.Write([]byte(strings.Repeat("x", 2*MaxReqSize))); err != nil {
		t.Fatal(err)
	}
	closedByProxy(t, s, c)
}

// A request that is not JSON ends the connection and the session (as before).
func TestStratumClosesTheConnectionOfAMalformedRequest(t *testing.T) {
	s, low, _, _ := testPortsProxy(t)
	c := loggedIn(t, s, low)
	if _, err := c.conn.Write([]byte("not json\n")); err != nil {
		t.Fatal(err)
	}
	closedByProxy(t, s, c)
}

package api

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testHTTPServer() *http.Server {
	s := &ApiServer{config: &ApiConfig{Listen: "127.0.0.1:8080"}}
	return s.httpServer()
}

func TestHTTPServerLimitsEveryPhaseOfAConnection(t *testing.T) {
	srv := testHTTPServer()
	if srv.Addr != "127.0.0.1:8080" {
		t.Errorf("listening on %q, want the config's 127.0.0.1:8080", srv.Addr)
	}
	limits := map[string]time.Duration{
		"ReadHeaderTimeout": srv.ReadHeaderTimeout,
		"ReadTimeout":       srv.ReadTimeout,
		"WriteTimeout":      srv.WriteTimeout,
		"IdleTimeout":       srv.IdleTimeout,
	}
	for name, limit := range limits {
		if limit <= 0 {
			t.Errorf("%s is not set: a connection can stay in that phase for ever", name)
		}
	}
	if srv.ReadHeaderTimeout > srv.ReadTimeout {
		t.Errorf("ReadHeaderTimeout %v is longer than the whole request's ReadTimeout %v", srv.ReadHeaderTimeout, srv.ReadTimeout)
	}
	// the faucet answers after its node did, within the faucet timeout (10s in the example config)
	if srv.WriteTimeout < 30*time.Second {
		t.Errorf("WriteTimeout %v can cut a faucet reply", srv.WriteTimeout)
	}
	// nginx keeps an idle connection for up to 75s; this side must not be the first to close it
	if srv.IdleTimeout <= 75*time.Second {
		t.Errorf("IdleTimeout %v closes connections a reverse proxy still holds", srv.IdleTimeout)
	}
}

func TestHTTPServerKeepsTheAPIRoutes(t *testing.T) {
	srv := testHTTPServer()
	// the routes that answer without the backend
	cases := []struct {
		method, path string
		status       int
		body         string
	}{
		{"GET", "/api/miners", http.StatusOK, "{}\n"},
		{"GET", "/api/blocks", http.StatusOK, "{}\n"},
		{"GET", "/api/payments", http.StatusOK, "{}\n"},
		{"GET", "/api/faucet", http.StatusOK, "{\"enabled\":false}\n"},
		{"POST", "/api/faucet", http.StatusServiceUnavailable, "{\"error\":\"Faucet is not configured\"}\n"},
		{"GET", "/api/accounts/0x1234", http.StatusNotFound, ""},
		{"GET", "/api/nothing", http.StatusNotFound, ""},
		{"GET", "/", http.StatusNotFound, ""},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		if w.Code != c.status || w.Body.String() != c.body {
			t.Errorf("%s %s answered %d %q, want %d %q", c.method, c.path, w.Code, w.Body.String(), c.status, c.body)
		}
	}
}

// A client that opens a connection and never finishes its request is dropped (Slowloris).
func TestHTTPServerClosesAConnectionThatSendsNoRequest(t *testing.T) {
	srv := testHTTPServer()
	// the limit itself is checked above; a short one keeps the test short
	srv.ReadHeaderTimeout = 50 * time.Millisecond

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(listener)
	defer srv.Close()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// headers that never end
	if _, err := conn.Write([]byte("GET /api/blocks HTTP/1.1\r\nHost: pool\r\n")); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("reading from the stalled connection gave %v, want it closed by the server", err)
	}
}

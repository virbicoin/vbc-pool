package proxy

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testHTTPServer() *http.Server {
	s := &ProxyServer{config: &Config{Proxy: Proxy{LimitHeadersSize: 1024}}}
	return s.httpServer(newPort(Port{Difficulty: 2000000000, Http: "127.0.0.1:8888"}))
}

func TestHTTPServerLimitsEveryPhaseOfAConnection(t *testing.T) {
	srv := testHTTPServer()
	if srv.Addr != "127.0.0.1:8888" || srv.MaxHeaderBytes != 1024 {
		t.Errorf("listening on %q with headers up to %d bytes, want the config's 127.0.0.1:8888 and 1024", srv.Addr, srv.MaxHeaderBytes)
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
	// a share that solves a block is answered after up to four node requests of 10s each
	if srv.WriteTimeout < 40*time.Second {
		t.Errorf("WriteTimeout %v can cut the reply to a share that solves a block", srv.WriteTimeout)
	}
	// nginx keeps an idle connection for up to 75s; this side must not be the first to close it
	if srv.IdleTimeout <= 75*time.Second {
		t.Errorf("IdleTimeout %v closes connections a reverse proxy still holds", srv.IdleTimeout)
	}
}

func TestHTTPServerKeepsTheMiningRoutes(t *testing.T) {
	srv := testHTTPServer()
	login := "/0x" + strings.Repeat("1", 40)
	cases := map[string]int{
		login:              http.StatusMethodNotAllowed, // the mining handler, which takes POST only
		login + "/rig-1":   http.StatusMethodNotAllowed,
		"/":                http.StatusNotFound,
		"/0x1234":          http.StatusNotFound,
		login + "/rig/one": http.StatusNotFound,
	}
	for path, want := range cases {
		w := httptest.NewRecorder()
		srv.Handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Errorf("GET %s answered %d, want %d", path, w.Code, want)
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
	if _, err := conn.Write([]byte("POST /0x" + strings.Repeat("1", 40) + " HTTP/1.1\r\nHost: pool\r\n")); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("reading from the stalled connection gave %v, want it closed by the server", err)
	}
}

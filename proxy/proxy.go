package proxy

import (
	"encoding/json"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"

	"github.com/virbicoin/vbc-pool/policy"
	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/util"
)

type ProxyServer struct {
	config *Config
	// templateMu lets one refresh of the block template run at a time. A refresh reads the
	// template, asks the node and stores a new one; two of them at once (the timer's and the one
	// after a found block) could store the older work last and drop the newer from the backlog.
	templateMu         sync.Mutex
	blockTemplate      atomic.Value
	upstream           int32
	upstreams          []*rpc.RPCClient
	backend            *storage.RedisClient
	ports              []*port
	policy             *policy.PolicyServer
	hashrateExpiration time.Duration
	failsCount         int64

	// Stratum: the sessions of every stratum port (nil when no port has stratum)
	sessionsMu sync.RWMutex
	sessions   map[*Session]struct{}
	timeout    time.Duration
}

// port is a mining port as the proxy serves it.
type port struct {
	Port
	target string // the share target of its difficulty
}

func newPort(p Port) *port {
	return &port{Port: p, target: util.GetTargetHex(p.Difficulty)}
}

// shareDifficulty is the difficulty a share must meet on the port, for work whose block has the
// difficulty blockDiff: the port's, or the block's when that is lower. A miner sends only the
// solutions that meet the share target it was given, so a share target above the block's would
// keep back every block solution between the two: at three times the block's difficulty, two
// blocks in three.
func (p *port) shareDifficulty(blockDiff *big.Int) int64 {
	if blockDiff != nil && blockDiff.Sign() > 0 && blockDiff.IsInt64() && blockDiff.Int64() < p.Difficulty {
		return blockDiff.Int64()
	}
	return p.Difficulty
}

// jobTarget is the share target that goes with the work of t on the port.
func (p *port) jobTarget(t *BlockTemplate) string {
	if d := p.shareDifficulty(t.headers[t.Header].diff); d < p.Difficulty {
		return util.GetTargetHex(d)
	}
	return p.target
}

type Session struct {
	ip   string
	enc  *json.Encoder
	port *port // the port the miner came in on: its share difficulty

	// Stratum
	sync.Mutex
	conn  *net.TCPConn
	login string
}

func NewProxy(cfg *Config, backend *storage.RedisClient) *ProxyServer {
	if len(cfg.Name) == 0 {
		log.Fatal("You must set instance name")
	}
	ports, err := cfg.Proxy.MiningPorts()
	if err != nil {
		log.Fatalf("Config error: %v", err)
	}
	policy := policy.Start(&cfg.Proxy.Policy, backend)

	proxy := &ProxyServer{config: cfg, backend: backend, policy: policy}
	for _, p := range ports {
		proxy.ports = append(proxy.ports, newPort(p))
		log.Printf("Port: share difficulty %d, stratum %q, HTTP %q", p.Difficulty, p.Stratum, p.Http)
	}

	proxy.upstreams = make([]*rpc.RPCClient, len(cfg.Upstream))
	for i, v := range cfg.Upstream {
		proxy.upstreams[i] = rpc.NewRPCClient(v.Name, v.Url, v.Timeout)
		log.Printf("Upstream: %s => %s", v.Name, v.Url)
	}
	log.Printf("Default upstream: %s => %s", proxy.rpc().Name, proxy.rpc().Url)

	for _, p := range proxy.ports {
		if p.Stratum == "" {
			continue
		}
		if proxy.sessions == nil {
			proxy.sessions = make(map[*Session]struct{})
			proxy.timeout = util.MustParseDuration(cfg.Proxy.Stratum.Timeout)
		}
		go proxy.ListenTCP(p)
	}

	proxy.fetchBlockTemplate()

	proxy.hashrateExpiration = util.MustParseDuration(cfg.Proxy.HashrateExpiration)

	refreshIntv := util.MustParseDuration(cfg.Proxy.BlockRefreshInterval)
	refreshTimer := time.NewTimer(refreshIntv)
	log.Printf("Set block refresh every %v", refreshIntv)

	checkIntv := util.MustParseDuration(cfg.UpstreamCheckInterval)
	checkTimer := time.NewTimer(checkIntv)

	stateUpdateIntv := util.MustParseDuration(cfg.Proxy.StateUpdateInterval)
	stateUpdateTimer := time.NewTimer(stateUpdateIntv)

	go func() {
		for range refreshTimer.C {
			proxy.fetchBlockTemplate()
			refreshTimer.Reset(refreshIntv)
		}
	}()

	go func() {
		for range checkTimer.C {
			proxy.checkUpstreams()
			checkTimer.Reset(checkIntv)
		}
	}()

	go func() {
		for range stateUpdateTimer.C {
			t := proxy.currentBlockTemplate()
			if t != nil {
				err := backend.WriteNodeState(cfg.Name, t.Height, t.Difficulty)
				if err != nil {
					log.Printf("Failed to write node state to backend: %v", err)
					proxy.markSick()
				} else {
					proxy.markOk()
				}
			}
			stateUpdateTimer.Reset(stateUpdateIntv)
		}
	}()

	return proxy
}

// Limits on one HTTP mining connection, so that a client that sends its request slowly or never
// reads the reply cannot hold a connection open for ever (Slowloris). A miner's request is a few
// hundred bytes and is answered at once, so none of these is reached in normal mining:
//   - httpReadHeaderTimeout, httpReadTimeout: the request headers, and the whole request.
//   - httpWriteTimeout: from the end of the headers to the end of the reply. A share that solves
//     a block is submitted to the node (again while it gives no answer, with no new attempt after
//     15s: see blockSubmitWindow), and the work is read again, before the reply: each node request
//     within the upstream timeout (10s in the example config), about 50s at the very worst.
//   - httpIdleTimeout: a kept-alive connection without a request. Longer than the idle time of
//     common reverse proxies (60s to 75s in nginx), so that the proxy closes its connections first.
const (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 30 * time.Second
	httpWriteTimeout      = 60 * time.Second
	httpIdleTimeout       = 120 * time.Second
)

// Start opens the HTTP mining port of every port that has one.
func (s *ProxyServer) Start() {
	for _, p := range s.ports {
		if p.Http == "" {
			continue
		}
		go func(p *port) {
			log.Printf("Starting proxy on %v", p.Http)
			err := s.httpServer(p).ListenAndServe()
			if err != nil {
				log.Fatalf("Failed to start proxy: %v", err)
			}
		}(p)
	}
}

func (s *ProxyServer) httpServer(p *port) *http.Server {
	h := &httpPort{s: s, port: p}
	r := mux.NewRouter()
	r.Handle("/{login:0x[0-9a-fA-F]{40}}/{id:[0-9a-zA-Z-_]{1,8}}", h)
	r.Handle("/{login:0x[0-9a-fA-F]{40}}", h)
	return &http.Server{
		Addr:              p.Http,
		Handler:           r,
		MaxHeaderBytes:    s.config.Proxy.LimitHeadersSize,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
	}
}

func (s *ProxyServer) rpc() *rpc.RPCClient {
	i := atomic.LoadInt32(&s.upstream)
	return s.upstreams[i]
}

func (s *ProxyServer) checkUpstreams() {
	candidate := int32(0)
	backup := false

	for i, v := range s.upstreams {
		if v.Check() && !backup {
			candidate = int32(i)
			backup = true
		}
	}

	if s.upstream != candidate {
		log.Printf("Switching to %v upstream", s.upstreams[candidate].Name)
		atomic.StoreInt32(&s.upstream, candidate)
	}
}

// httpPort serves HTTP mining on one port.
type httpPort struct {
	s    *ProxyServer
	port *port
}

func (h *httpPort) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s := h.s
	if r.Method != "POST" {
		s.writeError(w, 405, "rpc: POST method required, received "+r.Method)
		return
	}
	ip := s.remoteAddr(r)
	if !s.policy.IsBanned(ip) {
		s.handleClient(w, r, ip, h.port)
	}
}

func (s *ProxyServer) remoteAddr(r *http.Request) string {
	if s.config.Proxy.BehindReverseProxy {
		ip := r.Header.Get("X-Forwarded-For")
		if len(ip) > 0 && net.ParseIP(ip) != nil {
			return ip
		}
	}
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	return ip
}

func (s *ProxyServer) handleClient(w http.ResponseWriter, r *http.Request, ip string, p *port) {
	if r.ContentLength > s.config.Proxy.LimitBodySize {
		log.Printf("Socket flood from %s", ip)
		s.policy.ApplyMalformedPolicy(ip)
		http.Error(w, "Request too large", http.StatusExpectationFailed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.config.Proxy.LimitBodySize)
	defer r.Body.Close()

	cs := &Session{ip: ip, enc: json.NewEncoder(w), port: p}
	dec := json.NewDecoder(r.Body)
	for {
		var req JSONRpcReq
		if err := dec.Decode(&req); err == io.EOF {
			break
		} else if err != nil {
			log.Printf("Malformed request from %v: %v", ip, err)
			s.policy.ApplyMalformedPolicy(ip)
			return
		}
		cs.handleMessage(s, r, &req)
	}
}

func (cs *Session) handleMessage(s *ProxyServer, r *http.Request, req *JSONRpcReq) {
	if req.Id == nil {
		log.Printf("Missing RPC id from %s", cs.ip)
		s.policy.ApplyMalformedPolicy(cs.ip)
		return
	}

	vars := mux.Vars(r)
	login := strings.ToLower(vars["login"])

	if !util.IsValidHexAddress(login) {
		errReply := &ErrorReply{Code: -1, Message: "Invalid login"}
		if err := cs.sendError(req.Id, errReply); err != nil {
			log.Printf("Failed to send error response: %v", err)
		}
		return
	}
	if !s.policy.ApplyLoginPolicy(login, cs.ip) {
		errReply := &ErrorReply{Code: -1, Message: "You are blacklisted"}
		if err := cs.sendError(req.Id, errReply); err != nil {
			log.Printf("Failed to send error response: %v", err)
		}
		return
	}

	// Handle RPC methods
	switch req.Method {
	case "eth_getWork":
		reply, errReply := s.handleGetWorkRPC(cs)
		if errReply != nil {
			if err := cs.sendError(req.Id, errReply); err != nil {
				log.Printf("Failed to send error response: %v", err)
			}
			break
		}
		if err := cs.sendResult(req.Id, &reply); err != nil {
			log.Printf("Failed to send result: %v", err)
		}
	case "eth_submitWork":
		if req.Params != nil {
			var params []string
			err := json.Unmarshal(req.Params, &params)
			if err != nil {
				log.Printf("Unable to parse params from %v", cs.ip)
				s.policy.ApplyMalformedPolicy(cs.ip)
				break
			}
			reply, errReply := s.handleSubmitRPC(cs, login, vars["id"], params)
			if errReply != nil {
				if err := cs.sendError(req.Id, errReply); err != nil {
					log.Printf("Failed to send error response: %v", err)
				}
				break
			}
			if err := cs.sendResult(req.Id, &reply); err != nil {
				log.Printf("Failed to send result: %v", err)
			}
		} else {
			s.policy.ApplyMalformedPolicy(cs.ip)
			errReply := &ErrorReply{Code: -1, Message: "Malformed request"}
			if err := cs.sendError(req.Id, errReply); err != nil {
				log.Printf("Failed to send error response: %v", err)
			}
		}
	case "eth_getBlockByNumber":
		reply := s.handleGetBlockByNumberRPC(cs)
		if err := cs.sendResult(req.Id, reply); err != nil {
			log.Printf("Failed to send result: %v", err)
		}
	case "eth_submitHashrate":
		if err := cs.sendResult(req.Id, true); err != nil {
			log.Printf("Failed to send result: %v", err)
		}
	default:
		errReply := s.handleUnknownRPC(cs, req.Method)
		if err := cs.sendError(req.Id, errReply); err != nil {
			log.Printf("Failed to send error response: %v", err)
		}
	}
}

func (cs *Session) sendResult(id json.RawMessage, result interface{}) error {
	message := JSONRpcResp{Id: id, Version: "2.0", Error: nil, Result: result}
	return cs.enc.Encode(&message)
}

func (cs *Session) sendError(id json.RawMessage, reply *ErrorReply) error {
	message := JSONRpcResp{Id: id, Version: "2.0", Error: reply}
	return cs.enc.Encode(&message)
}

func (s *ProxyServer) writeError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
}

func (s *ProxyServer) currentBlockTemplate() *BlockTemplate {
	t := s.blockTemplate.Load()
	if t != nil {
		return t.(*BlockTemplate)
	} else {
		return nil
	}
}

func (s *ProxyServer) markSick() {
	atomic.AddInt64(&s.failsCount, 1)
}

func (s *ProxyServer) isSick() bool {
	x := atomic.LoadInt64(&s.failsCount)
	if s.config.Proxy.HealthCheck && x >= s.config.Proxy.MaxFails {
		return true
	}
	return false
}

func (s *ProxyServer) markOk() {
	atomic.StoreInt64(&s.failsCount, 0)
}

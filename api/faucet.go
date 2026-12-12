package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/virbicoin/vbc-pool/rpc"
	"github.com/virbicoin/vbc-pool/storage"
	"github.com/virbicoin/vbc-pool/util"
)

type FaucetConfig struct {
	Enabled         bool     `json:"enabled"`
	Amount          int64    `json:"amount"`          // Amount in wei (1e18 = 1 coin)
	CooldownMinutes int64    `json:"cooldownMinutes"` // Cooldown per address in minutes
	MaxDailyPerIP   int      `json:"maxDailyPerIP"`   // Max requests per IP (IPv6: per /64) per UTC day
	MaxDailyTotal   int      `json:"maxDailyTotal"`   // Max requests of everyone together per UTC day
	Address         string   `json:"address"`         // Faucet wallet address
	Daemon          string   `json:"daemon"`          // RPC endpoint
	Timeout         string   `json:"timeout"`
	Gas             string   `json:"gas"`
	GasPrice        string   `json:"gasPrice"`
	AutoGas         bool     `json:"autoGas"`
	AllowedOrigins  []string `json:"allowedOrigins"` // Sites whose pages may call the faucet; "https://*.example.com" covers subdomains (empty = any)
	TrustProxy      bool     `json:"trustProxy"`     // Behind nginx: take the client IP from X-Real-IP, which nginx sets
	Symbol          string   `json:"symbol"`         // Coin symbol (e.g., "VBC")
}

type FaucetServer struct {
	config  *FaucetConfig
	backend *storage.RedisClient
	rpc     *rpc.RPCClient

	// Rate limiting. One lock for all of it: a request takes its place in every limit at once,
	// before the coins are sent, so requests that arrive together cannot all pass the checks.
	limitsMu      sync.Mutex
	day           int64            // start of the UTC day the counts below belong to (Unix seconds)
	dayTotal      int              // requests of everyone today
	ipRequests    map[string]int   // requests per client IP today
	addrCooldowns map[string]int64 // when each address last got coins

	// Statistics
	totalRequests   int64
	totalSent       *big.Int // in wei (use big.Int to avoid int64 overflow)
	uniqueAddresses map[string]bool
	statsMu         sync.RWMutex
}

type FaucetRequest struct {
	Address string `json:"address"`
}

type FaucetResponse struct {
	Success           bool   `json:"success"`
	Message           string `json:"message,omitempty"`
	Error             string `json:"error,omitempty"`
	TxHash            string `json:"txHash,omitempty"`
	Amount            int64  `json:"amount,omitempty"`
	AmountFormatted   string `json:"amountFormatted,omitempty"`
	Symbol            string `json:"symbol,omitempty"`
	RemainingRequests int    `json:"remainingRequests,omitempty"`
	CooldownSeconds   int64  `json:"cooldownSeconds,omitempty"`
}

func NewFaucetServer(cfg *FaucetConfig, backend *storage.RedisClient) *FaucetServer {
	f := &FaucetServer{
		config:          cfg,
		backend:         backend,
		ipRequests:      make(map[string]int),
		addrCooldowns:   make(map[string]int64),
		totalSent:       big.NewInt(0),
		uniqueAddresses: make(map[string]bool),
	}
	if cfg.Enabled && (cfg.MaxDailyPerIP <= 0 || cfg.MaxDailyTotal <= 0) {
		// Without both limits one client, or everyone together, could empty the faucet wallet.
		log.Printf("Faucet: maxDailyPerIP and maxDailyTotal must both be above 0; the faucet stays off")
		cfg.Enabled = false
	}
	if cfg.Enabled {
		f.rpc = rpc.NewRPCClient("Faucet", cfg.Daemon, cfg.Timeout)
		// Load persistent statistics from Redis
		f.loadStats()
		// Start cleanup goroutine to prevent memory leaks
		go f.cleanupLoop()
	}
	return f
}

// cleanupLoop periodically removes expired entries from rate limiting maps
func (f *FaucetServer) cleanupLoop() {
	ticker := time.NewTicker(1 * time.Hour)
	defer ticker.Stop()

	for range ticker.C {
		f.cleanupExpiredEntries()
	}
}

// cleanupExpiredEntries drops the counts of past days and the cooldowns that have run out
func (f *FaucetServer) cleanupExpiredEntries() {
	now := time.Now().Unix()
	cooldownSeconds := f.config.CooldownMinutes * 60

	f.limitsMu.Lock()
	f.rollDay(now)
	for addr, lastRequest := range f.addrCooldowns {
		if now-lastRequest > cooldownSeconds {
			delete(f.addrCooldowns, addr)
		}
	}
	ips, addresses := len(f.ipRequests), len(f.addrCooldowns)
	f.limitsMu.Unlock()

	log.Printf("Faucet cleanup: IP entries=%d, Address entries=%d", ips, addresses)
}

func (f *FaucetServer) GetStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	f.setCORSHeaders(w, r)
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	reply := map[string]interface{}{
		"enabled": f.config.Enabled,
	}
	if f.config.Enabled {
		reply["amount"] = f.config.Amount
		reply["cooldownMinutes"] = f.config.CooldownMinutes
		reply["symbol"] = f.config.Symbol
		reply["maxDailyPerIP"] = f.config.MaxDailyPerIP

		// Format amount for display (convert from wei to coins)
		amountBig := big.NewInt(f.config.Amount)
		reply["amountFormatted"] = formatWeiToCoins(amountBig)

		// Add statistics
		f.statsMu.RLock()
		reply["stats"] = map[string]interface{}{
			"totalRequests":      f.totalRequests,
			"totalSent":          f.totalSent.String(),
			"totalSentFormatted": formatWeiToCoins(f.totalSent),
			"uniqueAddresses":    len(f.uniqueAddresses),
		}
		f.statsMu.RUnlock()

		// Get faucet wallet balance
		if f.rpc != nil {
			balance, err := f.rpc.GetBalance(f.config.Address)
			if err == nil {
				reply["balance"] = balance.String() // Use string to avoid int64 overflow
				reply["balanceFormatted"] = formatWeiToCoins(balance)
			}
		}
	}

	json.NewEncoder(w).Encode(reply)
}

// formatWeiToCoins converts wei (big.Int) to human-readable coin format
func formatWeiToCoins(wei *big.Int) string {
	if wei == nil || wei.Sign() <= 0 {
		return "0"
	}
	// 1 coin = 1e18 wei
	ether := new(big.Float).SetInt(wei)
	divisor := new(big.Float).SetInt(big.NewInt(1e18))
	result := new(big.Float).Quo(ether, divisor)

	// Format with appropriate precision
	f64, _ := result.Float64()
	if f64 >= 1000 {
		return fmt.Sprintf("%.2f", f64)
	} else if f64 >= 1 {
		return fmt.Sprintf("%.4f", f64)
	} else if f64 >= 0.0001 {
		return fmt.Sprintf("%.6f", f64)
	}
	return fmt.Sprintf("%.8f", f64)
}

// setCORSHeaders lets the allowed sites read the faucet's answers (and pass the preflight of a JSON POST)
func (f *FaucetServer) setCORSHeaders(w http.ResponseWriter, r *http.Request) {
	if len(f.config.AllowedOrigins) == 0 {
		// No restriction configured, allow all (development mode)
		w.Header().Set("Access-Control-Allow-Origin", "*")
		return
	}
	w.Header().Set("Vary", "Origin")
	if origin := r.Header.Get("Origin"); f.originAllowed(origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
}

// originAllowed reports whether origin is in allowedOrigins. An entry is an exact origin
// ("https://pool.example.com") or covers the subdomains of a domain ("https://*.example.com").
func (f *FaucetServer) originAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	for _, allowed := range f.config.AllowedOrigins {
		if origin == allowed {
			return true
		}
		scheme, domain, wildcard := strings.Cut(allowed, "://*.")
		if !wildcard {
			continue
		}
		host, ok := strings.CutPrefix(origin, scheme+"://")
		if ok && len(host) > len(domain)+1 && strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

// fromAnotherSite reports a browser request sent by a page of a site that may not use the faucet. Without this,
// any web page could make its visitors' browsers ask for coins for the page owner, each from a visitor's own IP.
// With allowedOrigins the Origin header decides; without, the browser's Sec-Fetch-Site does. Clients other than
// browsers send neither, and they ask from their own IP anyway.
func (f *FaucetServer) fromAnotherSite(r *http.Request) bool {
	if len(f.config.AllowedOrigins) > 0 {
		origin := r.Header.Get("Origin")
		return origin != "" && !f.originAllowed(origin)
	}
	return r.Header.Get("Sec-Fetch-Site") == "cross-site"
}

func (f *FaucetServer) HandleRequest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	f.setCORSHeaders(w, r)
	w.Header().Set("Cache-Control", "no-cache")

	// Handle CORS preflight
	if r.Method == "OPTIONS" {
		w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Method not allowed"})
		return
	}

	if !f.config.Enabled {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Faucet is disabled"})
		return
	}

	if f.fromAnotherSite(r) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Requests from this site are not accepted"})
		return
	}
	// A page on another site can send a form or text/plain body without asking first; a JSON body
	// needs a preflight, which only the allowed sites pass (setCORSHeaders).
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Send the request as JSON"})
		return
	}

	// Limit request body size to prevent DoS (max 1KB)
	r.Body = http.MaxBytesReader(w, r.Body, 1024)

	// Parse request
	var req FaucetRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Invalid request body"})
		return
	}

	// Validate address
	address := strings.ToLower(req.Address)
	if !util.IsValidHexAddress(address) {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Invalid wallet address"})
		return
	}

	ip := f.clientIP(r)
	now := time.Now().Unix()
	remaining, status, refusal := f.reserve(ip, address, now)
	if refusal != nil {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(refusal)
		return
	}

	// Send transaction
	txHash, err := f.sendFaucetTransaction(address)
	if err != nil {
		if !mayHaveReachedTheNode(err) {
			f.release(ip, address, now)
		}
		log.Printf("Faucet transaction failed for %s: %v", address, err)
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(FaucetResponse{Error: "Transaction failed. Please try again later."})
		return
	}

	f.recordStats(address)

	// Convert wei to coin units for display (1 coin = 1e18 wei)
	amountInCoins := float64(f.config.Amount) / 1e18
	symbol := f.config.Symbol
	if symbol == "" {
		symbol = "coins" // fallback if not configured
	}
	log.Printf("Faucet: sent %.6f %s to %s, tx: %s", amountInCoins, symbol, address, txHash)

	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(FaucetResponse{
		Success:           true,
		Message:           fmt.Sprintf("Successfully sent %.6f %s to %s", amountInCoins, symbol, address),
		TxHash:            txHash,
		Amount:            f.config.Amount,
		AmountFormatted:   fmt.Sprintf("%.6f", amountInCoins),
		Symbol:            symbol,
		RemainingRequests: remaining,
	})
}

func (f *FaucetServer) sendFaucetTransaction(to string) (string, error) {
	// Get gas limit
	gas := util.String2Big(f.config.Gas)

	// Get gas price
	var gasPrice *big.Int
	if f.config.AutoGas {
		gasPrice = big.NewInt(0) // Will be auto-determined by node
	} else {
		gasPrice = util.String2Big(f.config.GasPrice)
	}

	// Amount to send
	amount := big.NewInt(f.config.Amount)

	// Send transaction using pool's address (configured in faucet config)
	txHash, err := f.rpc.SendTransaction(
		f.config.Address,
		to,
		hexutil.EncodeBig(gas),
		hexutil.EncodeBig(gasPrice),
		hexutil.EncodeBig(amount),
		f.config.AutoGas,
	)
	if err != nil {
		return "", err
	}
	if txHash == "" {
		return "", errors.New("the node returned no transaction hash")
	}

	return txHash, nil
}

// rollDay starts the counts of a new UTC day. Call it with limitsMu held.
func (f *FaucetServer) rollDay(now int64) {
	if day := now - now%86400; day != f.day {
		f.day = day
		f.dayTotal = 0
		f.ipRequests = make(map[string]int)
	}
}

// reserve takes the request's place in the IP's count, the address's cooldown and the day's total, all at once.
// It returns the requests the IP has left today, or the status and answer of a refusal.
func (f *FaucetServer) reserve(ip, address string, now int64) (int, int, *FaucetResponse) {
	f.limitsMu.Lock()
	defer f.limitsMu.Unlock()
	f.rollDay(now)

	if f.ipRequests[ip] >= f.config.MaxDailyPerIP {
		return 0, http.StatusTooManyRequests, &FaucetResponse{
			Error: "Too many requests from your IP. Please try again tomorrow.",
		}
	}
	if lastRequest, ok := f.addrCooldowns[address]; ok {
		if wait := lastRequest + f.config.CooldownMinutes*60 - now; wait > 0 {
			return 0, http.StatusTooManyRequests, &FaucetResponse{
				Error:           fmt.Sprintf("This address is on cooldown. Please wait %d minutes.", wait/60),
				CooldownSeconds: wait,
			}
		}
	}
	if f.dayTotal >= f.config.MaxDailyTotal {
		return 0, http.StatusServiceUnavailable, &FaucetResponse{
			Error: "The faucet has given out today's coins. Please try again tomorrow.",
		}
	}

	f.ipRequests[ip]++
	f.dayTotal++
	f.addrCooldowns[address] = now
	return f.config.MaxDailyPerIP - f.ipRequests[ip], 0, nil
}

// release gives back the place reserve took at now, after a send that did not happen.
func (f *FaucetServer) release(ip, address string, now int64) {
	f.limitsMu.Lock()
	defer f.limitsMu.Unlock()

	if f.day == now-now%86400 { // otherwise a new day has already cleared the counts
		if f.ipRequests[ip] > 0 {
			f.ipRequests[ip]--
		}
		if f.dayTotal > 0 {
			f.dayTotal--
		}
	}
	if f.addrCooldowns[address] == now {
		delete(f.addrCooldowns, address)
	}
}

// mayHaveReachedTheNode reports whether a failed send could still have reached the node: the request went out and
// the exchange broke (a timeout, a dropped connection), so the transaction may be in its pool. Such a place is kept,
// so that the address is not paid twice. When the node answered with an error, or could not be reached at all,
// nothing was sent and the place is given back.
func mayHaveReachedTheNode(err error) bool {
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		return false
	}
	var opErr *net.OpError
	return !errors.As(err, &opErr) || opErr.Op != "dial"
}

// recordStats counts a payout in the statistics and saves them to Redis
func (f *FaucetServer) recordStats(address string) {
	f.statsMu.Lock()
	f.totalRequests++
	f.totalSent.Add(f.totalSent, big.NewInt(f.config.Amount))
	f.uniqueAddresses[address] = true
	f.statsMu.Unlock()

	// Persist statistics to Redis
	f.saveStats(address)
}

// clientIP is the key the per-IP limit counts by. Behind nginx (trustProxy) it is X-Real-IP, which nginx sets
// from the connection and which overwrites whatever the client sent; X-Forwarded-For and the request body are the
// client's own words and are not used. Without a valid X-Real-IP, or without trustProxy, it is the address of the
// connection. IPv6 clients are counted per /64, the block one line usually gets.
func (f *FaucetServer) clientIP(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if f.config.TrustProxy {
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(realIP) != nil {
			host = realIP
		}
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return host
	}
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// Redis key constants for faucet statistics
const (
	faucetTotalRequestsKey   = "faucet:stats:totalRequests"
	faucetTotalSentKey       = "faucet:stats:totalSent"
	faucetUniqueAddressesKey = "faucet:stats:uniqueAddresses"
)

// loadStats loads persistent statistics from Redis
func (f *FaucetServer) loadStats() {
	if f.backend == nil {
		return
	}
	client := f.backend.Client()
	ctx := context.Background()

	// Load total requests
	totalRequests, err := client.Get(ctx, faucetTotalRequestsKey).Int64()
	if err == nil {
		f.totalRequests = totalRequests
	}

	// Load total sent as string to handle values that exceed int64
	totalSentStr, err := client.Get(ctx, faucetTotalSentKey).Result()
	if err == nil && totalSentStr != "" {
		sent := new(big.Int)
		if _, ok := sent.SetString(totalSentStr, 10); ok {
			// If the value is negative (int64 overflow in Redis), recalculate from totalRequests
			if sent.Sign() < 0 {
				// The value overflowed in Redis. Recalculate: totalRequests * amount
				corrected := new(big.Int).Mul(big.NewInt(f.totalRequests), big.NewInt(f.config.Amount))
				f.totalSent = corrected
				// Fix the value in Redis
				client.Set(ctx, faucetTotalSentKey, corrected.String(), 0)
				log.Printf("Faucet: corrected overflowed totalSent from %s to %s", totalSentStr, corrected.String())
			} else {
				f.totalSent = sent
			}
		}
	}

	// Load unique addresses
	addresses, err := client.SMembers(ctx, faucetUniqueAddressesKey).Result()
	if err == nil {
		f.statsMu.Lock()
		for _, addr := range addresses {
			f.uniqueAddresses[addr] = true
		}
		f.statsMu.Unlock()
	}

	log.Printf("Faucet: loaded stats - requests=%d, sent=%s, uniqueAddresses=%d",
		f.totalRequests, f.totalSent.String(), len(f.uniqueAddresses))
}

// saveStats saves statistics to Redis
func (f *FaucetServer) saveStats(address string) {
	if f.backend == nil {
		return
	}
	client := f.backend.Client()
	ctx := context.Background()

	// Use pipeline for efficiency
	// Store totalSent as string to avoid int64 overflow in Redis
	f.statsMu.RLock()
	totalSentStr := f.totalSent.String()
	f.statsMu.RUnlock()

	pipe := client.Pipeline()
	pipe.Incr(ctx, faucetTotalRequestsKey)
	pipe.Set(ctx, faucetTotalSentKey, totalSentStr, 0)
	pipe.SAdd(ctx, faucetUniqueAddressesKey, address)
	_, err := pipe.Exec(ctx)
	if err != nil {
		log.Printf("Faucet: failed to save stats to Redis: %v", err)
	}
}

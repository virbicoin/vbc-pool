package storage

import (
	"context"
	"net"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

// SentinelConfig points the pool at a Redis master that Redis Sentinel
// watches. The pool asks the Sentinels where the master is, and when Sentinel
// promotes a replica it drops its connections to the old master and opens new
// ones to the new master.
type SentinelConfig struct {
	// Name is the master's name in the Sentinels' configuration
	// (`sentinel monitor <name> …`).
	Name string `json:"name"`
	// Nodes are the Sentinels to ask, as host:port. The pool also asks the
	// other Sentinels they report.
	Nodes []string `json:"nodes"`
	// Password is the Sentinels' own (their requirepass), if they have one.
	// The master's password is Config.Password.
	Password string `json:"password"`
	// AddressMap maps a host Sentinel reports (Redis hosts that replicate over
	// a private network know each other by private addresses) to a host this
	// pool can reach. Hosts not in the map are dialed as reported.
	AddressMap map[string]string `json:"addressMap"`
}

// A command waits for its reply however long it takes (see NewRedisClient),
// and that holds for the questions to the Sentinels too. So that a host that
// goes down without closing its connections does not hold them forever, the
// connections give up on a peer whose kernel stops answering: keep-alive
// probes as go-redis's own dialer sends them, and on Linux the same limit for
// data that is never acknowledged. A Redis that is only slow still answers
// both.
const (
	sentinelDialTimeout = 5 * time.Second
	deadPeerTimeout     = 45 * time.Second
)

var sentinelKeepAlive = net.KeepAliveConfig{
	Enable:   true,
	Idle:     30 * time.Second,
	Interval: 5 * time.Second,
	Count:    3,
}

// dialControl adjusts each socket before it connects. Only Linux sets it
// (sentinel_linux.go).
var dialControl func(network, address string, c syscall.RawConn) error

// newFailoverClient is redis.NewClient(opt) for the master Sentinel reports.
func newFailoverClient(s *SentinelConfig, opt *redis.Options) *redis.Client {
	return redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName:       s.Name,
		SentinelAddrs:    s.Nodes,
		SentinelPassword: s.Password,
		Dialer:           sentinelDialer(s.AddressMap),

		Password:      opt.Password,
		DB:            opt.DB,
		PoolSize:      opt.PoolSize,
		MaxRetries:    opt.MaxRetries,
		ReadTimeout:   opt.ReadTimeout,
		WriteTimeout:  opt.WriteTimeout,
		Protocol:      opt.Protocol,
		DialerRetries: opt.DialerRetries,
	})
}

// sentinelDialer dials the Sentinels, and the master at the address a
// Sentinel reported, with the host mapped through addressMap.
func sentinelDialer(addressMap map[string]string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:         sentinelDialTimeout,
		KeepAliveConfig: sentinelKeepAlive,
		Control:         dialControl,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, mapAddr(addr, addressMap))
	}
}

// mapAddr is host:port with the host replaced through addressMap when it is
// listed there.
func mapAddr(addr string, addressMap map[string]string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if mapped, ok := addressMap[host]; ok {
		return net.JoinHostPort(mapped, port)
	}
	return addr
}

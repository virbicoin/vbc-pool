package api

import (
	"context"
	"math/big"
	"testing"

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

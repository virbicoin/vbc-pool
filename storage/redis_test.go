package storage

import (
	"math/big"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

var r *RedisClient

const prefix = "test"

func TestMain(m *testing.M) {
	r = NewRedisClient(&Config{Endpoint: "127.0.0.1:6379"}, prefix)
	reset()
	c := m.Run()
	reset()
	os.Exit(c)
}

func TestWriteShareCheckExist(t *testing.T) {
	reset()

	exist, _ := r.WriteShare("x", "x", []string{"0x0", "0x0", "0x0"}, 10, 1008, 0)
	if exist {
		t.Error("PoW must not exist")
	}
	exist, _ = r.WriteShare("x", "x", []string{"0x0", "0x1", "0x0"}, 10, 1008, 0)
	if exist {
		t.Error("PoW must not exist")
	}
	exist, _ = r.WriteShare("x", "x", []string{"0x0", "0x0", "0x1"}, 100, 1010, 0)
	if exist {
		t.Error("PoW must not exist")
	}
	exist, _ = r.WriteShare("z", "x", []string{"0x0", "0x0", "0x1"}, 100, 1016, 0)
	if !exist {
		t.Error("PoW must exist")
	}
	exist, _ = r.WriteShare("x", "x", []string{"0x0", "0x0", "0x1"}, 100, 1025, 0)
	if exist {
		t.Error("PoW must not exist")
	}
}

func TestGetPayees(t *testing.T) {
	reset()

	n := 256
	for i := 0; i < n; i++ {
		r.client.HSet(ctx, r.formatKey("miners", strconv.Itoa(i)), "balance", strconv.Itoa(i))
	}

	var payees []string
	var err error
	payees, err = r.GetPayees()
	if err != nil {
		t.Errorf("Failed to get payees: %v", err)
	}
	if len(payees) != n {
		t.Error("Must return all payees")
	}
	m := make(map[string]struct{})
	for _, v := range payees {
		m[v] = struct{}{}
	}
	if len(m) != n {
		t.Error("Must be unique list")
	}
}

func TestGetBalance(t *testing.T) {
	reset()

	r.client.HSet(ctx, r.formatKey("miners:x"), "balance", "750")

	v, _ := r.GetBalance("x")
	if v != 750 {
		t.Error("Must return balance")
	}

	v, err := r.GetBalance("z")
	if v != 0 {
		t.Error("Must return 0 if account does not exist")
	}
	if err != nil {
		t.Error("Must not return error if account does not exist")
	}
}

func TestLockPayouts(t *testing.T) {
	reset()

	if err := r.LockPayouts("x", 1000); err != nil {
		t.Errorf("Failed to lock payouts: %v", err)
	}
	v := r.client.Get(ctx, "test:payments:lock").Val()
	if v != "x:1000" {
		t.Errorf("Invalid lock amount: %v", v)
	}

	err := r.LockPayouts("x", 100)
	if err == nil {
		t.Errorf("Must not overwrite lock")
	}
}

func TestUnlockPayouts(t *testing.T) {
	reset()

	r.client.Set(ctx, r.formatKey("payments:lock"), "x:1000", 0)

	if err := r.UnlockPayouts(); err != nil {
		t.Errorf("Failed to unlock payouts: %v", err)
	}
}

func TestIsPayoutsLocked(t *testing.T) {
	reset()

	if err := r.LockPayouts("x", 1000); err != nil {
		t.Errorf("Failed to lock payouts: %v", err)
	}
	if locked, _ := r.IsPayoutsLocked(); !locked {
		t.Errorf("Payouts must be locked")
	}
}

func TestUpdateBalance(t *testing.T) {
	reset()

	r.client.HSet(ctx,
		r.formatKey("miners:x"),
		map[string]string{"paid": "50", "balance": "1000"},
	)
	r.client.HSet(ctx,
		r.formatKey("finances"),
		map[string]string{"paid": "500", "balance": "10000"},
	)

	amount := int64(250)
	if err := r.UpdateBalance("x", amount); err != nil {
		t.Errorf("Failed to update balance: %v", err)
	}
	result := r.client.HGetAll(ctx, r.formatKey("miners:x")).Val()
	if result["pending"] != "250" {
		t.Error("Must set pending amount")
	}
	if result["balance"] != "750" {
		t.Error("Must deduct balance")
	}
	if result["paid"] != "50" {
		t.Error("Must not touch paid")
	}

	result = r.client.HGetAll(ctx, r.formatKey("finances")).Val()
	if result["pending"] != "250" {
		t.Error("Must set pool pending amount")
	}
	if result["balance"] != "9750" {
		t.Error("Must deduct pool balance")
	}
	if result["paid"] != "500" {
		t.Error("Must not touch pool paid")
	}

	rank := r.client.ZRank(ctx, r.formatKey("payments:pending"), join("x", amount)).Val()
	if rank != 0 {
		t.Error("Must add pending payment")
	}
}

func TestRollbackBalance(t *testing.T) {
	reset()

	r.client.HSet(ctx,
		r.formatKey("miners:x"),
		map[string]string{"paid": "100", "balance": "750", "pending": "250"},
	)
	r.client.HSet(ctx,
		r.formatKey("finances"),
		map[string]string{"paid": "500", "balance": "10000", "pending": "250"},
	)
	r.client.ZAdd(ctx, r.formatKey("payments:pending"), redis.Z{Score: 1, Member: "xx"})

	amount := int64(250)
	if err := r.RollbackBalance("x", amount); err != nil {
		t.Errorf("Failed to rollback balance: %v", err)
	}
	result := r.client.HGetAll(ctx, r.formatKey("miners:x")).Val()
	if result["paid"] != "100" {
		t.Error("Must not touch paid")
	}
	if result["balance"] != "1000" {
		t.Error("Must increase balance")
	}
	if result["pending"] != "0" {
		t.Error("Must deduct pending")
	}

	result = r.client.HGetAll(ctx, r.formatKey("finances")).Val()
	if result["paid"] != "500" {
		t.Error("Must not touch pool paid")
	}
	if result["balance"] != "10250" {
		t.Error("Must increase pool balance")
	}
	if result["pending"] != "0" {
		t.Error("Must deduct pool pending")
	}

	err := r.client.ZRank(ctx, r.formatKey("payments:pending"), join("x", amount)).Err()
	if err != redis.Nil {
		t.Errorf("Must remove pending payment")
	}
}

func TestWritePayment(t *testing.T) {
	reset()

	r.client.HSet(ctx,
		r.formatKey("miners:x"),
		map[string]string{"paid": "50", "balance": "1000", "pending": "250"},
	)
	r.client.HSet(ctx,
		r.formatKey("finances"),
		map[string]string{"paid": "500", "balance": "10000", "pending": "250"},
	)

	amount := int64(250)
	if err := r.WritePayment("x", "0x0", amount); err != nil {
		t.Errorf("Failed to write payment: %v", err)
	}
	result := r.client.HGetAll(ctx, r.formatKey("miners:x")).Val()
	if result["pending"] != "0" {
		t.Error("Must unset pending amount")
	}
	if result["balance"] != "1000" {
		t.Error("Must not touch balance")
	}
	if result["paid"] != "300" {
		t.Error("Must increase paid")
	}

	result = r.client.HGetAll(ctx, r.formatKey("finances")).Val()
	if result["pending"] != "0" {
		t.Error("Must deduct pool pending amount")
	}
	if result["balance"] != "10000" {
		t.Error("Must not touch pool balance")
	}
	if result["paid"] != "750" {
		t.Error("Must increase pool paid")
	}

	err := r.client.Get(ctx, r.formatKey("payments:lock")).Err()
	if err != redis.Nil {
		t.Errorf("Must release lock")
	}

	err = r.client.ZRank(ctx, r.formatKey("payments:pending"), join("x", amount)).Err()
	if err != redis.Nil {
		t.Error("Must remove pending payment")
	}
	err = r.client.ZRank(ctx, r.formatKey("payments:all"), join("0x0", "x", amount)).Err()
	if err == redis.Nil {
		t.Error("Must add payment to set")
	}
	err = r.client.ZRank(ctx, r.formatKey("payments:x"), join("0x0", amount)).Err()
	if err == redis.Nil {
		t.Error("Must add payment to set")
	}
}

func TestGetPendingPayments(t *testing.T) {
	reset()

	r.client.HSet(ctx,
		r.formatKey("miners:x"),
		map[string]string{"paid": "100", "balance": "750", "pending": "250"},
	)

	amount := int64(1000)
	if err := r.UpdateBalance("x", amount); err != nil {
		t.Errorf("Failed to update balance: %v", err)
	}
	pending := r.GetPendingPayments()

	if len(pending) != 1 {
		t.Error("Must return pending payment")
	}
	if pending[0].Amount != amount {
		t.Error("Must have corrent amount")
	}
	if pending[0].Address != "x" {
		t.Error("Must have corrent account")
	}
	if pending[0].Timestamp <= 0 {
		t.Error("Must have timestamp")
	}
}

func TestCollectLuckStats(t *testing.T) {
	reset()

	members := []redis.Z{
		redis.Z{Score: 0, Member: "1:0:0x0:0x0:0:100:100:0"},
	}
	r.client.ZAdd(ctx, r.formatKey("blocks:immature"), members...)
	members = []redis.Z{
		redis.Z{Score: 1, Member: "1:0:0x2:0x0:0:50:100:0"},
		redis.Z{Score: 2, Member: "0:1:0x1:0x0:0:100:100:0"},
		redis.Z{Score: 3, Member: "0:0:0x3:0x0:0:200:100:0"},
	}
	r.client.ZAdd(ctx, r.formatKey("blocks:matured"), members...)

	stats, _ := r.CollectLuckStats([]int{1, 2, 5, 10})
	expectedStats := map[string]interface{}{
		"1": map[string]float64{
			"luck": 1, "uncleRate": 1, "orphanRate": 0,
		},
		"2": map[string]float64{
			"luck": 0.75, "uncleRate": 0.5, "orphanRate": 0,
		},
		"4": map[string]float64{
			"luck": 1.125, "uncleRate": 0.5, "orphanRate": 0.25,
		},
	}

	if !reflect.DeepEqual(stats, expectedStats) {
		t.Error("Stats != expected stats")
	}
}

func TestCheck(t *testing.T) {
	if pong, err := r.Check(); err != nil || pong != "PONG" {
		t.Errorf("Check = %q, %v; want PONG", pong, err)
	}
}

func TestWriteNodeState(t *testing.T) {
	reset()

	if err := r.WriteNodeState("main", 1000, big.NewInt(123456789)); err != nil {
		t.Fatalf("Failed to write node state: %v", err)
	}
	nodes, err := r.GetNodeStates()
	if err != nil {
		t.Fatalf("Failed to read node states: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("Nodes = %d, want 1", len(nodes))
	}
	node := nodes[0]
	if node["name"] != "main" || node["height"] != "1000" || node["difficulty"] != "123456789" {
		t.Errorf("Unexpected node state: %v", node)
	}
	if beat, _ := strconv.ParseInt(node["lastBeat"].(string), 10, 64); beat <= 0 {
		t.Errorf("Must record the node's last beat, got %v", node["lastBeat"])
	}
}

func TestWriteShare(t *testing.T) {
	reset()

	if _, err := r.WriteShare("x", "rig1", []string{"0x1", "0x2", "0x3"}, 100, 1000, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
	if _, err := r.WriteShare("x", "rig1", []string{"0x4", "0x5", "0x6"}, 50, 1000, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
	if v := r.client.HGet(ctx, r.formatKey("shares", "roundCurrent"), "x").Val(); v != "150" {
		t.Errorf("Round shares of x = %q, want 150", v)
	}
	if v := r.client.HGet(ctx, r.formatKey("stats"), "roundShares").Val(); v != "150" {
		t.Errorf("Pool round shares = %q, want 150", v)
	}
	if n := r.client.ZCard(ctx, r.formatKey("hashrate")).Val(); n != 2 {
		t.Errorf("Pool hashrate entries = %d, want 2", n)
	}
	if n := r.client.ZCard(ctx, r.formatKey("hashrate", "x")).Val(); n != 2 {
		t.Errorf("Hashrate entries of x = %d, want 2", n)
	}
	if ttl := r.client.TTL(ctx, r.formatKey("hashrate", "x")).Val(); ttl <= 0 || ttl > time.Hour {
		t.Errorf("Hashrate of x expires in %v, want (0, 1h]", ttl)
	}
	if v := r.client.HGet(ctx, r.formatKey("miners", "x"), "lastShare").Val(); v == "" {
		t.Error("Must record the time of the last share")
	}
}

// writeRound records shares from x and y, then a block found by x at
// height 1001 with nonce 0xb: the round holds 300 from each.
func writeRound(t *testing.T) {
	t.Helper()
	if _, err := r.WriteShare("x", "rig1", []string{"0x1", "0x0", "0x0"}, 100, 1001, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
	if _, err := r.WriteShare("y", "rig1", []string{"0x2", "0x0", "0x0"}, 300, 1001, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
	exist, err := r.WriteBlock("x", "rig1", []string{"0xb", "0xpow", "0xmix"}, 200, 5000, 1001, time.Hour)
	if err != nil {
		t.Fatalf("Failed to write block: %v", err)
	}
	if exist {
		t.Fatal("A new block must not count as a duplicate")
	}
}

func TestWriteBlock(t *testing.T) {
	reset()
	writeRound(t)

	if err := r.client.HGet(ctx, r.formatKey("stats"), "roundShares").Err(); err != redis.Nil {
		t.Errorf("Must reset the pool's round shares, got %v", err)
	}
	if v := r.client.HGet(ctx, r.formatKey("stats"), "lastBlockFound").Val(); v == "" {
		t.Error("Must record when the block was found")
	}
	if v := r.client.ZScore(ctx, r.formatKey("finders"), "x").Val(); v != 1 {
		t.Errorf("Blocks of x in finders = %v, want 1", v)
	}
	if v := r.client.HGet(ctx, r.formatKey("miners", "x"), "blocksFound").Val(); v != "1" {
		t.Errorf("Blocks found by x = %q, want 1", v)
	}
	if r.client.Exists(ctx, r.formatKey("shares", "roundCurrent")).Val() != 0 {
		t.Error("Must close the current round")
	}
	shares, err := r.GetRoundShares(1001, "0xb")
	if err != nil {
		t.Fatalf("Failed to read round shares: %v", err)
	}
	if want := map[string]int64{"x": 300, "y": 300}; !reflect.DeepEqual(shares, want) {
		t.Errorf("Round shares = %v, want %v", shares, want)
	}

	candidates, err := r.GetCandidates(1001)
	if err != nil {
		t.Fatalf("Failed to read candidates: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("Candidates = %d, want 1", len(candidates))
	}
	c := candidates[0]
	if c.Height != 1001 || c.RoundHeight != 1001 || c.Nonce != "0xb" || c.PowHash != "0xpow" ||
		c.MixDigest != "0xmix" || c.Difficulty != 5000 || c.TotalShares != 600 || c.Timestamp <= 0 {
		t.Errorf("Unexpected candidate: %+v", *c)
	}
	if below, _ := r.GetCandidates(1000); len(below) != 0 {
		t.Errorf("Candidates below the block's height = %d, want 0", len(below))
	}

	exist, err := r.WriteBlock("x", "rig1", []string{"0xb", "0xpow", "0xmix"}, 200, 5000, 1001, time.Hour)
	if err != nil || !exist {
		t.Errorf("The same block again: exist=%v err=%v, want a duplicate", exist, err)
	}
	if n := r.client.ZCard(ctx, r.formatKey("blocks", "candidates")).Val(); n != 1 {
		t.Errorf("Candidates after the duplicate = %d, want 1", n)
	}
}

func TestBlockMaturity(t *testing.T) {
	reset()
	writeRound(t)

	candidates, err := r.GetCandidates(1001)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("Candidates = %d, %v; want 1", len(candidates), err)
	}
	// The unlocker found the block one height above the round's.
	block := candidates[0]
	block.Height = 1002
	block.Hash = "0xhash"
	block.Reward = new(big.Int).Mul(big.NewInt(5), big.NewInt(1e18))
	if err := r.WriteImmatureBlock(block, map[string]int64{"x": 2000000000, "y": 2000000000}); err != nil {
		t.Fatalf("Failed to write immature block: %v", err)
	}

	if n := r.client.ZCard(ctx, r.formatKey("blocks", "candidates")).Val(); n != 0 {
		t.Errorf("Candidates = %d, want 0", n)
	}
	shares, _ := r.GetRoundShares(1002, "0xb")
	if want := map[string]int64{"x": 300, "y": 300}; !reflect.DeepEqual(shares, want) {
		t.Errorf("Round shares at the block's height = %v, want %v", shares, want)
	}
	for _, login := range []string{"x", "y"} {
		if v := r.client.HGet(ctx, r.formatKey("miners", login), "immature").Val(); v != "2000000000" {
			t.Errorf("Immature balance of %s = %q, want 2000000000", login, v)
		}
	}
	credits := r.client.HGetAll(ctx, r.formatKey("credits", "immature", int64(1002), "0xhash")).Val()
	if want := map[string]string{"x": "2000000000", "y": "2000000000"}; !reflect.DeepEqual(credits, want) {
		t.Errorf("Immature credits = %v, want %v", credits, want)
	}
	if v := r.client.HGet(ctx, r.formatKey("finances"), "immature").Val(); v != "4000000000" {
		t.Errorf("Pool immature = %q, want 4000000000", v)
	}

	immature, err := r.GetImmatureBlocks(1002)
	if err != nil || len(immature) != 1 {
		t.Fatalf("Immature blocks = %d, %v; want 1", len(immature), err)
	}
	b := immature[0]
	if b.Height != 1002 || b.RoundHeight != 1002 || b.Nonce != "0xb" || b.Hash != "0xhash" || b.Uncle || b.Orphan ||
		b.Difficulty != 5000 || b.TotalShares != 600 || b.ImmatureReward != "5000000000000000000" {
		t.Errorf("Unexpected immature block: %+v", *b)
	}
	if below, _ := r.GetImmatureBlocks(1001); len(below) != 0 {
		t.Errorf("Immature blocks below the block's height = %d, want 0", len(below))
	}

	b.Reward = new(big.Int).Mul(big.NewInt(5), big.NewInt(1e18))
	if err := r.WriteMaturedBlock(b, map[string]int64{"x": 2500000000, "y": 2500000000}); err != nil {
		t.Fatalf("Failed to write matured block: %v", err)
	}
	if r.client.Exists(ctx, r.formatRound(1002, "0xb")).Val() != 0 {
		t.Error("Must delete the round's shares")
	}
	if n := r.client.ZCard(ctx, r.formatKey("blocks", "immature")).Val(); n != 0 {
		t.Errorf("Immature blocks = %d, want 0", n)
	}
	matured := r.client.ZRangeWithScores(ctx, r.formatKey("blocks", "matured"), 0, -1).Val()
	if len(matured) != 1 || matured[0].Score != 1002 {
		t.Errorf("Matured blocks = %v, want one at 1002", matured)
	}
	for _, login := range []string{"x", "y"} {
		fields := r.client.HGetAll(ctx, r.formatKey("miners", login)).Val()
		if fields["immature"] != "0" || fields["balance"] != "2500000000" {
			t.Errorf("Miner %s = %v, want immature 0 and balance 2500000000", login, fields)
		}
	}
	credits = r.client.HGetAll(ctx, r.formatKey("credits", int64(1002), "0xhash")).Val()
	if want := map[string]string{"x": "2500000000", "y": "2500000000"}; !reflect.DeepEqual(credits, want) {
		t.Errorf("Credits = %v, want %v", credits, want)
	}
	if r.client.Exists(ctx, r.formatKey("credits", "immature", int64(1002), "0xhash")).Val() != 0 {
		t.Error("Must delete the immature credits")
	}
	all := r.client.ZRangeWithScores(ctx, r.formatKey("credits", "all"), 0, -1).Val()
	if len(all) != 1 || all[0].Score != 1002 || !strings.HasPrefix(all[0].Member.(string), "0xhash:") ||
		!strings.HasSuffix(all[0].Member.(string), ":5000000000000000000") {
		t.Errorf("Credit log = %v, want one entry for 0xhash", all)
	}
	finances := r.client.HGetAll(ctx, r.formatKey("finances")).Val()
	if finances["balance"] != "5000000000" || finances["immature"] != "0" || finances["totalMined"] != "5000000000" ||
		finances["lastCreditHeight"] != "1002" || finances["lastCreditHash"] != "0xhash" {
		t.Errorf("Unexpected pool finances: %v", finances)
	}
}

func TestWritePendingOrphans(t *testing.T) {
	reset()
	writeRound(t)

	candidates, err := r.GetCandidates(1001)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("Candidates = %d, %v; want 1", len(candidates), err)
	}
	candidates[0].Orphan = true
	if err := r.WritePendingOrphans(candidates); err != nil {
		t.Fatalf("Failed to write pending orphans: %v", err)
	}
	if n := r.client.ZCard(ctx, r.formatKey("blocks", "candidates")).Val(); n != 0 {
		t.Errorf("Candidates = %d, want 0", n)
	}
	immature, err := r.GetImmatureBlocks(1001)
	if err != nil || len(immature) != 1 {
		t.Fatalf("Immature blocks = %d, %v; want 1", len(immature), err)
	}
	if b := immature[0]; !b.Orphan || b.Hash != "0x0" || b.Nonce != "0xb" {
		t.Errorf("Unexpected orphan: %+v", *b)
	}
}

func TestWriteOrphan(t *testing.T) {
	reset()
	writeRound(t)

	candidates, err := r.GetCandidates(1001)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("Candidates = %d, %v; want 1", len(candidates), err)
	}
	block := candidates[0]
	block.Hash = "0xhash"
	block.Reward = big.NewInt(5000)
	if err := r.WriteImmatureBlock(block, map[string]int64{"x": 2000000000, "y": 1000000000}); err != nil {
		t.Fatalf("Failed to write immature block: %v", err)
	}
	immature, err := r.GetImmatureBlocks(1001)
	if err != nil || len(immature) != 1 {
		t.Fatalf("Immature blocks = %d, %v; want 1", len(immature), err)
	}
	// A reorganization took the block away while it was immature.
	orphan := immature[0]
	orphan.Orphan = true
	if err := r.WriteOrphan(orphan); err != nil {
		t.Fatalf("Failed to write orphan: %v", err)
	}

	if r.client.Exists(ctx, r.formatRound(1001, "0xb")).Val() != 0 {
		t.Error("Must delete the round's shares")
	}
	if n := r.client.ZCard(ctx, r.formatKey("blocks", "immature")).Val(); n != 0 {
		t.Errorf("Immature blocks = %d, want 0", n)
	}
	matured := r.client.ZRange(ctx, r.formatKey("blocks", "matured"), 0, -1).Val()
	if len(matured) != 1 || !strings.HasPrefix(matured[0], "0:1:0xb:0xhash:") {
		t.Errorf("Matured blocks = %v, want the orphan", matured)
	}
	for _, login := range []string{"x", "y"} {
		fields := r.client.HGetAll(ctx, r.formatKey("miners", login)).Val()
		if fields["immature"] != "0" || fields["balance"] != "" {
			t.Errorf("Miner %s = %v, want immature 0 and no balance", login, fields)
		}
	}
	if r.client.Exists(ctx, r.formatKey("credits", "immature", int64(1001), "0xhash")).Val() != 0 {
		t.Error("Must delete the immature credits")
	}
	if n := r.client.ZCard(ctx, r.formatKey("credits", "all")).Val(); n != 0 {
		t.Errorf("Credit log entries = %d, want 0", n)
	}
	finances := r.client.HGetAll(ctx, r.formatKey("finances")).Val()
	if finances["immature"] != "0" || finances["balance"] != "" {
		t.Errorf("Pool finances = %v, want immature 0 and no balance", finances)
	}
}

func TestIsMinerExists(t *testing.T) {
	reset()

	if exists, err := r.IsMinerExists("x"); err != nil || exists {
		t.Errorf("Unknown miner: exists=%v err=%v", exists, err)
	}
	r.client.HSet(ctx, r.formatKey("miners", "x"), "balance", "1")
	if exists, err := r.IsMinerExists("x"); err != nil || !exists {
		t.Errorf("Known miner: exists=%v err=%v", exists, err)
	}
}

func TestGetMinerStats(t *testing.T) {
	reset()

	r.client.HSet(ctx, r.formatKey("miners", "x"), map[string]string{"balance": "100", "immature": "5", "lastShare": "123"})
	r.client.ZAdd(ctx, r.formatKey("payments", "x"),
		redis.Z{Score: 10, Member: "0xtx1:10"},
		redis.Z{Score: 20, Member: "0xtx2:20"},
		redis.Z{Score: 30, Member: "0xtx3:30"},
	)
	r.client.HSet(ctx, r.formatKey("shares", "roundCurrent"), "x", "777")

	stats, err := r.GetMinerStats("x", 2)
	if err != nil {
		t.Fatalf("Failed to read miner stats: %v", err)
	}
	want := map[string]interface{}{
		"stats": map[string]interface{}{"balance": int64(100), "immature": int64(5), "lastShare": int64(123)},
		"payments": []map[string]interface{}{
			{"timestamp": int64(30), "tx": "0xtx3", "amount": int64(30)},
			{"timestamp": int64(20), "tx": "0xtx2", "amount": int64(20)},
		},
		"paymentsTotal": int64(3),
		"roundShares":   int64(777),
	}
	if !reflect.DeepEqual(stats, want) {
		t.Errorf("Miner stats = %v, want %v", stats, want)
	}

	// A miner with no share in the current round is not an error.
	stats, err = r.GetMinerStats("z", 2)
	if err != nil {
		t.Fatalf("Stats of a miner without shares: %v", err)
	}
	if stats["roundShares"] != int64(0) || stats["paymentsTotal"] != int64(0) {
		t.Errorf("Stats of a miner without shares = %v", stats)
	}
}

func TestFlushStaleStats(t *testing.T) {
	reset()

	now := time.Now().Unix()
	r.client.ZAdd(ctx, r.formatKey("hashrate"),
		redis.Z{Score: float64(now - 1200), Member: "100:x:rig1:1"},
		redis.Z{Score: float64(now - 60), Member: "100:x:rig1:2"},
	)
	r.client.ZAdd(ctx, r.formatKey("hashrate", "x"),
		redis.Z{Score: float64(now - 4*3600), Member: "100:rig1:0"},
		redis.Z{Score: float64(now - 60), Member: "100:rig1:2"},
	)
	r.client.ZAdd(ctx, r.formatKey("hashrate", "y"), redis.Z{Score: float64(now - 5*3600), Member: "50:rig9:0"})

	total, err := r.FlushStaleStats(10*time.Minute, 3*time.Hour)
	if err != nil {
		t.Fatalf("Failed to flush stale stats: %v", err)
	}
	if total != 3 {
		t.Errorf("Removed %d entries, want 3", total)
	}
	if n := r.client.ZCard(ctx, r.formatKey("hashrate")).Val(); n != 1 {
		t.Errorf("Pool hashrate entries = %d, want 1", n)
	}
	if n := r.client.ZCard(ctx, r.formatKey("hashrate", "x")).Val(); n != 1 {
		t.Errorf("Hashrate entries of x = %d, want 1", n)
	}
	if r.client.Exists(ctx, r.formatKey("hashrate", "y")).Val() != 0 {
		t.Error("Must drop the hashrate of a miner that is gone")
	}
}

func TestCollectStats(t *testing.T) {
	reset()

	now := time.Now().Unix()
	r.client.ZAdd(ctx, r.formatKey("hashrate"),
		redis.Z{Score: float64(now - 100), Member: "600:x:rig1:1"},
		redis.Z{Score: float64(now - 50), Member: "600:x:rig1:2"},
		redis.Z{Score: float64(now - 500), Member: "1200:y:rig1:3"},
		redis.Z{Score: float64(now - 700), Member: "1200:z:rig1:4"},
	)
	r.client.HSet(ctx, r.formatKey("stats"), map[string]string{"roundShares": "1000", "lastBlockFound": "123"})
	r.client.ZAdd(ctx, r.formatKey("blocks", "candidates"), redis.Z{Score: 1001, Member: "0xn:0xp:0xm:111:5000:600"})
	r.client.ZAdd(ctx, r.formatKey("blocks", "immature"), redis.Z{Score: 1000, Member: "0:0:0xi:0xh:222:5000:600:5"})
	r.client.ZAdd(ctx, r.formatKey("blocks", "matured"),
		redis.Z{Score: 900, Member: "0:0:0x1:0xa:1:5000:600:5"},
		redis.Z{Score: 901, Member: "0:0:0x2:0xb:2:5000:600:5"},
		redis.Z{Score: 902, Member: "0:0:0x3:0xc:3:5000:600:5"},
	)
	r.client.ZAdd(ctx, r.formatKey("payments", "all"),
		redis.Z{Score: 10, Member: "0xt1:x:10"},
		redis.Z{Score: 20, Member: "0xt2:y:20"},
		redis.Z{Score: 30, Member: "0xt3:x:30"},
	)

	stats, err := r.CollectStats(10*time.Minute, 2, 2)
	if err != nil {
		t.Fatalf("Failed to collect stats: %v", err)
	}
	if want := map[string]interface{}{"roundShares": int64(1000), "lastBlockFound": int64(123)}; !reflect.DeepEqual(stats["stats"], want) {
		t.Errorf("Pool stats = %v, want %v", stats["stats"], want)
	}
	candidates := stats["candidates"].([]*BlockData)
	if len(candidates) != 1 || candidates[0].Nonce != "0xn" || stats["candidatesTotal"] != int64(1) {
		t.Errorf("Candidates = %d (total %v)", len(candidates), stats["candidatesTotal"])
	}
	immature := stats["immature"].([]*BlockData)
	if len(immature) != 1 || immature[0].Hash != "0xh" || stats["immatureTotal"] != int64(1) {
		t.Errorf("Immature blocks = %d (total %v)", len(immature), stats["immatureTotal"])
	}
	matured := stats["matured"].([]*BlockData)
	if len(matured) != 2 || matured[0].Height != 902 || matured[1].Height != 901 || stats["maturedTotal"] != int64(3) {
		t.Errorf("Matured blocks = %d (total %v), want the newest 2 of 3", len(matured), stats["maturedTotal"])
	}
	payments := stats["payments"].([]map[string]interface{})
	if len(payments) != 2 || payments[0]["tx"] != "0xt3" || payments[0]["address"] != "x" ||
		payments[0]["amount"] != int64(30) || stats["paymentsTotal"] != int64(3) {
		t.Errorf("Payments = %v (total %v), want the newest 2 of 3", payments, stats["paymentsTotal"])
	}
	miners := stats["miners"].(map[string]Miner)
	if stats["minersTotal"] != 2 || len(miners) != 2 {
		t.Errorf("Miners = %v, want x and y", miners)
	}
	if miners["x"].HR != 2 || miners["x"].Offline || miners["y"].HR != 2 || !miners["y"].Offline {
		t.Errorf("Miners = %+v, want x online and y offline at 2 H/s each", miners)
	}
	if stats["hashrate"] != int64(4) {
		t.Errorf("Pool hashrate = %v, want 4", stats["hashrate"])
	}
	if n := r.client.ZCard(ctx, r.formatKey("hashrate")).Val(); n != 3 {
		t.Errorf("Pool hashrate entries = %d, want 3 (the one outside the window dropped)", n)
	}
}

func TestCollectWorkersStats(t *testing.T) {
	reset()

	now := time.Now().Unix()
	r.client.ZAdd(ctx, r.formatKey("hashrate", "x"),
		redis.Z{Score: float64(now - 100), Member: "1200:rig1:1"},
		redis.Z{Score: float64(now - 2000), Member: "1200:rig1:2"},
		redis.Z{Score: float64(now - 1000), Member: "3500:rig2:3"},
		redis.Z{Score: float64(now - 3*3600 - 100), Member: "100:rig3:4"},
	)

	stats, err := r.CollectWorkersStats(10*time.Minute, 3*time.Hour, "x")
	if err != nil {
		t.Fatalf("Failed to collect worker stats: %v", err)
	}
	workers := stats["workers"].(map[string]Worker)
	if len(workers) != 2 || stats["workersTotal"] != 2 {
		t.Fatalf("Workers = %v, want rig1 and rig2", workers)
	}
	if w := workers["rig1"]; w.HR != 2 || w.TotalHR != 1 || w.Offline {
		t.Errorf("rig1 = %+v, want 2 H/s now, 1 H/s overall, online", w)
	}
	if w := workers["rig2"]; w.HR != 0 || w.TotalHR != 3 || !w.Offline {
		t.Errorf("rig2 = %+v, want 0 H/s now, 3 H/s overall, offline", w)
	}
	if stats["workersOnline"] != int64(1) || stats["workersOffline"] != int64(1) {
		t.Errorf("Online %v, offline %v; want 1 and 1", stats["workersOnline"], stats["workersOffline"])
	}
	if stats["hashrate"] != int64(4) || stats["currentHashrate"] != int64(2) {
		t.Errorf("Hashrate %v, current %v; want 4 and 2", stats["hashrate"], stats["currentHashrate"])
	}
	if n := r.client.ZCard(ctx, r.formatKey("hashrate", "x")).Val(); n != 3 {
		t.Errorf("Hashrate entries of x = %d, want 3 (the one outside the large window dropped)", n)
	}
}

func TestAccessLists(t *testing.T) {
	reset()

	if list, err := r.GetBlacklist(); err != nil || len(list) != 0 {
		t.Errorf("Empty blacklist = %v, %v", list, err)
	}
	r.client.SAdd(ctx, r.formatKey("blacklist"), "0xbad")
	r.client.SAdd(ctx, r.formatKey("whitelist"), "10.0.0.1", "10.0.0.2")

	if list, err := r.GetBlacklist(); err != nil || !reflect.DeepEqual(list, []string{"0xbad"}) {
		t.Errorf("Blacklist = %v, %v; want [0xbad]", list, err)
	}
	list, err := r.GetWhitelist()
	sort.Strings(list)
	if err != nil || !reflect.DeepEqual(list, []string{"10.0.0.1", "10.0.0.2"}) {
		t.Errorf("Whitelist = %v, %v; want [10.0.0.1 10.0.0.2]", list, err)
	}
}

func reset() {
	keys := r.client.Keys(ctx, r.prefix+":*").Val()
	for _, k := range keys {
		r.client.Del(ctx, k)
	}
}

// A proxy that stopped writing its state (stopped, or renamed when its config changed) is left out
// after nodeStateMaxAge: the website reads the height of whichever node comes first.
func TestGetNodeStatesLeavesOutSilentProxies(t *testing.T) {
	reset()
	defer reset()
	if err := r.WriteNodeState("live", 100, big.NewInt(5)); err != nil {
		t.Fatal(err)
	}
	silent := strconv.FormatInt(time.Now().Unix()-nodeStateMaxAge-60, 10)
	r.client.HSet(ctx, r.formatKey("nodes"), "gone:name", "gone", "gone:height", "90", "gone:difficulty", "5", "gone:lastBeat", silent)
	r.client.HSet(ctx, r.formatKey("nodes"), "broken:name", "broken", "broken:height", "90")

	nodes, err := r.GetNodeStates()
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0]["name"] != "live" || nodes[0]["height"] != "100" {
		t.Fatalf("nodes %v, want only the one that wrote its state now", nodes)
	}
}

// A new connection is dialed once, as redis.v3 did: a Redis host that does not answer at all costs
// a command one DialTimeout (5 seconds) rather than five of them.
func TestRedisIsDialedOncePerConnection(t *testing.T) {
	clients := map[string]*RedisClient{
		"endpoint": NewRedisClient(&Config{Endpoint: "127.0.0.1:6379"}, "dialtest"),
		"sentinel": NewRedisClient(&Config{Sentinel: &SentinelConfig{Name: "dialtest", Nodes: []string{"127.0.0.1:26379"}}}, "dialtest"),
	}
	for name, c := range clients {
		if got := c.client.Options().DialerRetries; got != 1 {
			t.Errorf("%s: %d dial attempts, want 1", name, got)
		}
		c.client.Close()
	}
}

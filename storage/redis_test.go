package storage

import (
	"math/big"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/virbicoin/vbc-pool/storage/redistest"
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

func TestUnlockPayouts(t *testing.T) {
	reset()

	r.client.Set(ctx, r.formatKey("payments:lock"), "x:1000", 0)

	if err := r.UnlockPayouts(); err != nil {
		t.Errorf("Failed to unlock payouts: %v", err)
	}
	if locked, _ := r.IsPayoutsLocked(); locked {
		t.Errorf("Payouts must be unlocked")
	}
}

func TestIsPayoutsLocked(t *testing.T) {
	reset()

	r.client.Set(ctx, r.formatKey("payments:lock"), "x:1000", 0)
	if locked, _ := r.IsPayoutsLocked(); !locked {
		t.Errorf("Payouts must be locked")
	}
}

// accounts sets up the miner x and the pool's totals for the payout tests.
func accounts() {
	reset()
	r.client.HSet(ctx, r.formatKey("miners:x"), map[string]string{"paid": "50", "balance": "1000"})
	r.client.HSet(ctx, r.formatKey("finances"), map[string]string{"paid": "500", "balance": "10000"})
}

func payoutOf250() *Payout {
	return &Payout{Login: "x", Amount: 250, Nonce: 7, TxHash: "0xabc", Raw: "0xf86b"}
}

// expectPayoutState checks the miner x, the pool's totals, the lock and the pending row against
// one of the three states a payout of 250 leaves: "none" (not begun, or cancelled), "pending"
// (begun) and "paid" (finished).
func expectPayoutState(t *testing.T, when, state string) {
	t.Helper()
	want := map[string][2]map[string]string{
		"none":    {{"balance": "1000", "paid": "50"}, {"balance": "10000", "paid": "500"}},
		"pending": {{"balance": "750", "pending": "250", "paid": "50"}, {"balance": "9750", "pending": "250", "paid": "500"}},
		"paid":    {{"balance": "750", "pending": "0", "paid": "300"}, {"balance": "9750", "pending": "0", "paid": "750"}},
	}[state]
	for i, key := range []string{"miners:x", "finances"} {
		got := r.client.HGetAll(ctx, r.formatKey(key)).Val()
		for _, field := range []string{"balance", "pending", "paid"} {
			// a cancelled payout leaves pending at 0, one that never began leaves it out
			if got[field] != want[i][field] && !(state == "none" && field == "pending" && got[field] == "0") {
				t.Errorf("%s: %s %s = %q, want %q", when, key, field, got[field], want[i][field])
			}
		}
	}
	lock, rows := r.client.Get(ctx, r.formatKey("payments:lock")).Val(), r.client.ZRange(ctx, r.formatKey("payments:pending"), 0, -1).Val()
	record, err := r.GetPayout()
	if err != nil {
		t.Fatalf("%s: GetPayout: %v", when, err)
	}
	if state == "pending" {
		if lock != "x:250" || len(rows) != 1 || rows[0] != "x:250" || record == nil {
			t.Errorf("%s: lock %q, pending rows %v, record %+v; want the payout of 250 to x under way", when, lock, rows, record)
		}
	} else if lock != "" || len(rows) != 0 || record != nil {
		t.Errorf("%s: lock %q, pending rows %v, record %+v; want no payout under way", when, lock, rows, record)
	}
	all := r.client.ZRange(ctx, r.formatKey("payments:all"), 0, -1).Val()
	own := r.client.ZRange(ctx, r.formatKey("payments:x"), 0, -1).Val()
	if state == "paid" {
		if len(all) != 1 || all[0] != "0xabc:x:250" || len(own) != 1 || own[0] != "0xabc:250" {
			t.Errorf("%s: payments %v and %v, want the one of 0xabc", when, all, own)
		}
	} else if len(all) != 0 || len(own) != 0 {
		t.Errorf("%s: payments %v and %v, want none", when, all, own)
	}
}

func TestBeginPayout(t *testing.T) {
	accounts()
	expectPayoutState(t, "before", "none")

	p := payoutOf250()
	if err := r.BeginPayout(p); err != nil {
		t.Fatalf("BeginPayout: %v", err)
	}
	expectPayoutState(t, "begun", "pending")
	got, err := r.GetPayout()
	if err != nil || got == nil {
		t.Fatalf("GetPayout: %+v, %v", got, err)
	}
	if got.Login != "x" || got.Amount != 250 || got.Nonce != 7 || got.TxHash != "0xabc" || got.Raw != "0xf86b" || got.Debited <= 0 || got.Sent != 0 {
		t.Errorf("The record is %+v, want what was begun, debited now and not sent", got)
	}

	if err := r.MarkPayoutSent(p); err != nil {
		t.Fatalf("MarkPayoutSent: %v", err)
	}
	if got, _ := r.GetPayout(); got == nil || got.Sent <= 0 {
		t.Errorf("The record is %+v, want it marked as sent", got)
	}
	expectPayoutState(t, "sent", "pending")
}

// One payout at a time: a second one is refused while the first is under way, also for another
// miner, and while payouts are locked by hand or by an older version. It changes nothing.
func TestBeginPayoutRefusesASecondPayout(t *testing.T) {
	accounts()
	r.client.HSet(ctx, r.formatKey("miners:y"), "balance", "400")
	if err := r.BeginPayout(payoutOf250()); err != nil {
		t.Fatalf("BeginPayout: %v", err)
	}
	for _, second := range []*Payout{
		{Login: "x", Amount: 250, Nonce: 7, TxHash: "0xabc", Raw: "0xf86b"},
		{Login: "x", Amount: 100, Nonce: 8, TxHash: "0xdef", Raw: "0xf86c"},
		{Login: "y", Amount: 400, Nonce: 8, TxHash: "0xdef", Raw: "0xf86c"},
	} {
		if err := r.BeginPayout(second); err != ErrPayoutUnderWay {
			t.Errorf("A second payout (%+v): %v, want ErrPayoutUnderWay", second, err)
		}
	}
	expectPayoutState(t, "after the second", "pending")
	if got := r.client.HGetAll(ctx, r.formatKey("miners:y")).Val(); got["balance"] != "400" || got["pending"] != "" {
		t.Errorf("The other miner has %v, want the balance untouched", got)
	}

	accounts()
	r.client.Set(ctx, r.formatKey("payments:lock"), "z:1", 0)
	if err := r.BeginPayout(payoutOf250()); err != ErrPayoutUnderWay {
		t.Errorf("A payout while payouts are locked: %v, want ErrPayoutUnderWay", err)
	}
	if got := r.client.HGetAll(ctx, r.formatKey("miners:x")).Val(); got["balance"] != "1000" || got["pending"] != "" {
		t.Errorf("The miner has %v, want the balance untouched", got)
	}
}

// A payout of more than the balance is refused and changes nothing: the balance was paid out
// meanwhile, by a second payer that runs by mistake.
func TestBeginPayoutRefusesMoreThanTheBalance(t *testing.T) {
	for _, login := range []string{"x", "nobody"} {
		accounts()
		p := &Payout{Login: login, Amount: 1001, Nonce: 7, TxHash: "0xabc", Raw: "0xf86b"}
		if err := r.BeginPayout(p); err != ErrBalanceTooSmall {
			t.Errorf("A payout of 1001 to %s: %v, want ErrBalanceTooSmall", login, err)
		}
		expectPayoutState(t, "refused for "+login, "none")
	}
	// the whole balance can be paid
	accounts()
	if err := r.BeginPayout(&Payout{Login: "x", Amount: 1000, Nonce: 7, TxHash: "0xabc", Raw: "0xf86b"}); err != nil {
		t.Errorf("A payout of the whole balance: %v", err)
	}
	if err := r.BeginPayout(&Payout{Login: "x", Amount: 0, Nonce: 7, TxHash: "0xabc", Raw: "0xf86b"}); err == nil {
		t.Error("A payout of nothing was begun")
	}
}

// A payout is begun whole or not at all, and once: when the request does not reach Redis nothing
// is debited, and when only the answer is lost the payout is there, with its signed transaction,
// and cannot be begun again.
func TestBeginPayoutOnceWhenRedisFails(t *testing.T) {
	accounts()
	c := faultyClient(t, &redistest.Faults{Refuse: map[string]int{redistest.Script: 1}})
	if err := c.BeginPayout(payoutOf250()); err == nil {
		t.Fatal("BeginPayout that did not reach Redis gave no error")
	}
	expectPayoutState(t, "refused", "none")

	c = faultyClient(t, &redistest.Faults{Lose: map[string]int{redistest.Script: 1}})
	if err := c.BeginPayout(payoutOf250()); err == nil {
		t.Fatal("BeginPayout whose answer was lost gave no error")
	}
	expectPayoutState(t, "answer lost", "pending")
	if err := c.BeginPayout(payoutOf250()); err != ErrPayoutUnderWay {
		t.Errorf("BeginPayout again: %v, want ErrPayoutUnderWay", err)
	}
	expectPayoutState(t, "begun again", "pending")
}

// A payout is written as paid once: a second FinishPayout, after an answer that was lost or from a
// second payer, finds the record gone and changes nothing.
func TestFinishPayoutOnce(t *testing.T) {
	accounts()
	p := payoutOf250()
	if done, err := r.FinishPayout(p); err != nil || done {
		t.Fatalf("FinishPayout of a payout that was not begun: done=%v, %v; want it left alone", done, err)
	}
	expectPayoutState(t, "not begun", "none")

	if err := r.BeginPayout(p); err != nil {
		t.Fatalf("BeginPayout: %v", err)
	}
	other := &Payout{Login: "x", Amount: 250, Nonce: 7, TxHash: "0xother", Raw: "0xf86b"}
	if done, err := r.FinishPayout(other); err != nil || done {
		t.Fatalf("FinishPayout with another transaction: done=%v, %v; want it left alone", done, err)
	}
	expectPayoutState(t, "another transaction", "pending")

	c := faultyClient(t, &redistest.Faults{Lose: map[string]int{redistest.Script: 1}})
	if done, err := c.FinishPayout(p); err == nil || done {
		t.Fatalf("FinishPayout whose answer was lost: done=%v, %v; want an error", done, err)
	}
	expectPayoutState(t, "answer lost", "paid")
	if done, err := c.FinishPayout(p); err != nil || done {
		t.Fatalf("FinishPayout again: done=%v, %v; want it left alone", done, err)
	}
	expectPayoutState(t, "finished again", "paid")
	if done, err := r.CancelPayout(p); err != nil || done {
		t.Fatalf("CancelPayout of a finished payout: done=%v, %v; want it left alone", done, err)
	}
	expectPayoutState(t, "cancelled after it was paid", "paid")
}

// A cancelled payout is credited back once, and cannot be written as paid afterwards.
func TestCancelPayoutOnce(t *testing.T) {
	accounts()
	p := payoutOf250()
	if err := r.BeginPayout(p); err != nil {
		t.Fatalf("BeginPayout: %v", err)
	}
	c := faultyClient(t, &redistest.Faults{Lose: map[string]int{redistest.Script: 1}})
	if done, err := c.CancelPayout(p); err == nil || done {
		t.Fatalf("CancelPayout whose answer was lost: done=%v, %v; want an error", done, err)
	}
	expectPayoutState(t, "answer lost", "none")
	if done, err := c.CancelPayout(p); err != nil || done {
		t.Fatalf("CancelPayout again: done=%v, %v; want it left alone", done, err)
	}
	if done, err := r.FinishPayout(p); err != nil || done {
		t.Fatalf("FinishPayout of a cancelled payout: done=%v, %v; want it left alone", done, err)
	}
	expectPayoutState(t, "after all", "none")
	if err := r.MarkPayoutSent(p); err != nil {
		t.Errorf("MarkPayoutSent of a cancelled payout: %v", err)
	}
	if got, _ := r.GetPayout(); got != nil {
		t.Errorf("MarkPayoutSent of a cancelled payout left the record %+v", got)
	}
}

// A record that is not whole is an error, not "no payout": the payer must not begin another one.
func TestGetPayoutThatCannotBeRead(t *testing.T) {
	reset()
	if p, err := r.GetPayout(); p != nil || err != nil {
		t.Fatalf("GetPayout without a record: %+v, %v", p, err)
	}
	r.client.HSet(ctx, r.formatKey("payments:sending"), map[string]string{"login": "x", "amount": "250"})
	if p, err := r.GetPayout(); err == nil {
		t.Errorf("GetPayout of half a record: %+v, want an error", p)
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

func TestGetPendingPayments(t *testing.T) {
	accounts()
	if pending, err := r.GetPendingPayments(); err != nil || len(pending) != 0 {
		t.Fatalf("Pending payments before any payout: %v, %v", pending, err)
	}
	if err := r.BeginPayout(payoutOf250()); err != nil {
		t.Fatalf("BeginPayout: %v", err)
	}
	pending, err := r.GetPendingPayments()
	if err != nil || len(pending) != 1 {
		t.Fatalf("Pending payments: %v, %v; want the one that was begun", pending, err)
	}
	if pending[0].Amount != 250 || pending[0].Address != "x" || pending[0].Timestamp <= 0 {
		t.Errorf("The pending payment is %+v, want 250 to x with its time", pending[0])
	}

	// Redis cannot be asked: an error, not an empty list
	broken := NewRedisClient(&Config{Endpoint: "127.0.0.1:1"}, prefix)
	defer broken.client.Close()
	if pending, err := broken.GetPendingPayments(); err == nil {
		t.Errorf("Pending payments from a Redis that is not there: %v, want an error", pending)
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
	if written, err := r.WriteImmatureBlock(block, map[string]int64{"x": 2000000000, "y": 2000000000}); err != nil || !written {
		t.Fatalf("Failed to write immature block: written=%v, %v", written, err)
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
	if written, err := r.WriteMaturedBlock(b, map[string]int64{"x": 2500000000, "y": 2500000000}); err != nil || !written {
		t.Fatalf("Failed to write matured block: written=%v, %v", written, err)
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
	if moved, err := r.WritePendingOrphans(candidates); err != nil || moved != 1 {
		t.Fatalf("Failed to write pending orphans: moved=%d, %v", moved, err)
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
	if written, err := r.WriteImmatureBlock(block, map[string]int64{"x": 2000000000, "y": 1000000000}); err != nil || !written {
		t.Fatalf("Failed to write immature block: written=%v, %v", written, err)
	}
	immature, err := r.GetImmatureBlocks(1001)
	if err != nil || len(immature) != 1 {
		t.Fatalf("Immature blocks = %d, %v; want 1", len(immature), err)
	}
	// A reorganization took the block away while it was immature.
	orphan := immature[0]
	orphan.Orphan = true
	if written, err := r.WriteOrphan(orphan); err != nil || !written {
		t.Fatalf("Failed to write orphan: written=%v, %v", written, err)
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

// faultyClient is a second client on the test's Redis and prefix whose requests fail as f says.
func faultyClient(t *testing.T, f *redistest.Faults) *RedisClient {
	t.Helper()
	c := NewRedisClient(&Config{Endpoint: "127.0.0.1:6379"}, prefix)
	c.client.AddHook(f)
	t.Cleanup(func() { c.client.Close() })
	return c
}

// writeShares records the shares of writeRound without its block: 100 from x and 300 from y.
func writeShares(t *testing.T) {
	t.Helper()
	if _, err := r.WriteShare("x", "rig1", []string{"0x1", "0x0", "0x0"}, 100, 1001, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
	if _, err := r.WriteShare("y", "rig1", []string{"0x2", "0x0", "0x0"}, 300, 1001, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
}

var foundBlock = []string{"0xb", "0xpow", "0xmix"}

// A block is written whole or not at all. When Redis is not reached, nothing of it is there: the
// round goes on, and the solution is not known, so the same block can be written again. It used to
// be three requests, and a failure after the first left the solution known with no block written.
func TestWriteBlockThatDoesNotReachRedisLeavesNothing(t *testing.T) {
	reset()
	writeShares(t)
	c := faultyClient(t, &redistest.Faults{Refuse: map[string]int{redistest.Script: 1}})

	if _, err := c.WriteBlock("x", "rig1", foundBlock, 200, 5000, 1001, time.Hour); err == nil {
		t.Fatal("WriteBlock gave no error for a request that did not reach Redis")
	}
	if n := r.client.ZCard(ctx, r.formatKey("blocks", "candidates")).Val(); n != 0 {
		t.Errorf("Candidates = %d, want 0", n)
	}
	current := r.client.HGetAll(ctx, r.formatKey("shares", "roundCurrent")).Val()
	if want := map[string]string{"x": "100", "y": "300"}; !reflect.DeepEqual(current, want) {
		t.Errorf("Current round = %v, want %v untouched", current, want)
	}
	if v := r.client.HGet(ctx, r.formatKey("stats"), "roundShares").Val(); v != "400" {
		t.Errorf("Pool round shares = %q, want 400", v)
	}
	if v := r.client.HGet(ctx, r.formatKey("miners", "x"), "blocksFound").Val(); v != "" {
		t.Errorf("Blocks found by x = %q, want none", v)
	}

	exist, err := c.WriteBlock("x", "rig1", foundBlock, 200, 5000, 1001, time.Hour)
	if err != nil || exist {
		t.Fatalf("The same block again: exist=%v err=%v, want it written", exist, err)
	}
	candidates, _ := r.GetCandidates(1001)
	if len(candidates) != 1 || candidates[0].TotalShares != 600 {
		t.Fatalf("Candidates = %+v, want the block with 600 shares", candidates)
	}
}

// When the answer is lost on the way back, the block is there whole, with its candidate. Written
// again, it is a known solution and changes nothing. The candidate used to be a request of its own
// after the round was closed: a proxy that stopped in between left a closed round that no block
// was credited for.
func TestWriteBlockWhoseAnswerIsLostIsThereOnce(t *testing.T) {
	reset()
	writeShares(t)
	c := faultyClient(t, &redistest.Faults{Lose: map[string]int{redistest.Script: 1}})

	if _, err := c.WriteBlock("x", "rig1", foundBlock, 200, 5000, 1001, time.Hour); err == nil {
		t.Fatal("WriteBlock gave no error for an answer that was lost")
	}
	check := func(when string) {
		t.Helper()
		candidates, _ := r.GetCandidates(1001)
		if len(candidates) != 1 || candidates[0].Nonce != "0xb" || candidates[0].TotalShares != 600 || candidates[0].Difficulty != 5000 {
			t.Fatalf("%s: candidates = %+v, want the block with 600 shares", when, candidates)
		}
		shares, _ := r.GetRoundShares(1001, "0xb")
		if want := map[string]int64{"x": 300, "y": 300}; !reflect.DeepEqual(shares, want) {
			t.Errorf("%s: round shares = %v, want %v", when, shares, want)
		}
		if r.client.Exists(ctx, r.formatKey("shares", "roundCurrent"), r.formatKey("shares", "roundTotal")).Val() != 0 {
			t.Errorf("%s: the round is not closed, or its counter is left behind", when)
		}
		if v := r.client.HGet(ctx, r.formatKey("miners", "x"), "blocksFound").Val(); v != "1" {
			t.Errorf("%s: blocks found by x = %q, want 1", when, v)
		}
		if v := r.client.ZScore(ctx, r.formatKey("finders"), "x").Val(); v != 1 {
			t.Errorf("%s: blocks of x in finders = %v, want 1", when, v)
		}
	}
	check("after the lost answer")

	exist, err := c.WriteBlock("x", "rig1", foundBlock, 200, 5000, 1001, time.Hour)
	if err != nil || !exist {
		t.Fatalf("The same block again: exist=%v err=%v, want a known solution", exist, err)
	}
	check("after writing it again")
}

// The round's total is exact above 2^53, where a sum in the script's own numbers would not be.
func TestWriteBlockAddsUpLargeRoundsExactly(t *testing.T) {
	reset()
	const big53 = int64(9007199254740993) // 2^53 + 1
	if _, err := r.WriteShare("y", "rig1", []string{"0x2", "0x0", "0x0"}, big53, 1001, time.Hour); err != nil {
		t.Fatalf("Failed to write share: %v", err)
	}
	if _, err := r.WriteBlock("x", "rig1", foundBlock, big53, 5000, 1001, time.Hour); err != nil {
		t.Fatalf("Failed to write block: %v", err)
	}
	candidates, _ := r.GetCandidates(1001)
	if len(candidates) != 1 {
		t.Fatalf("Candidates = %d, want 1", len(candidates))
	}
	if got := candidates[0].TotalShares; got != 2*big53 {
		t.Fatalf("The round's total = %d, want %d", got, 2*big53)
	}
}

// immatureRound writes the round of writeRound as an immature block with 2 coins for x and 1 for y,
// and gives the block as the unlocker reads it back.
func immatureRound(t *testing.T) *BlockData {
	t.Helper()
	writeRound(t)
	candidates, err := r.GetCandidates(1001)
	if err != nil || len(candidates) != 1 {
		t.Fatalf("Candidates = %d, %v; want 1", len(candidates), err)
	}
	block := candidates[0]
	block.Hash = "0xhash"
	block.Reward = new(big.Int).Mul(big.NewInt(3), big.NewInt(1e18))
	if written, err := r.WriteImmatureBlock(block, map[string]int64{"x": 2000000000, "y": 1000000000}); err != nil || !written {
		t.Fatalf("Failed to write immature block: written=%v, %v", written, err)
	}
	immature, err := r.GetImmatureBlocks(1001)
	if err != nil || len(immature) != 1 {
		t.Fatalf("Immature blocks = %d, %v; want 1", len(immature), err)
	}
	immature[0].Reward = block.Reward
	return immature[0]
}

func expectFields(t *testing.T, when, key string, want map[string]string) {
	t.Helper()
	got := r.client.HGetAll(ctx, key).Val()
	for field, value := range want {
		if got[field] != value {
			t.Errorf("%s: %s %s = %q, want %q", when, key, field, got[field], value)
		}
	}
}

// A block that is handed in again is not written again: its round would be credited twice. That
// is what an unlocker does that reads its list, is restarted after part of it, and reads it again
// while a second one is at work.
func TestBlockIsWrittenOnce(t *testing.T) {
	reset()
	writeRound(t)
	candidates, _ := r.GetCandidates(1001)
	block := candidates[0]
	block.Hash = "0xhash"
	block.Reward = new(big.Int).Mul(big.NewInt(3), big.NewInt(1e18))
	rewards := map[string]int64{"x": 2000000000, "y": 1000000000}

	for i, want := range []bool{true, false} {
		written, err := r.WriteImmatureBlock(block, rewards)
		if err != nil || written != want {
			t.Fatalf("WriteImmatureBlock #%d: written=%v, %v; want %v", i+1, written, err, want)
		}
		when := "after immature write #" + strconv.Itoa(i+1)
		expectFields(t, when, r.formatKey("miners", "x"), map[string]string{"immature": "2000000000"})
		expectFields(t, when, r.formatKey("miners", "y"), map[string]string{"immature": "1000000000"})
		expectFields(t, when, r.formatKey("finances"), map[string]string{"immature": "3000000000"})
	}

	immature, _ := r.GetImmatureBlocks(1001)
	b := immature[0]
	b.Reward = block.Reward
	for i, want := range []bool{true, false} {
		written, err := r.WriteMaturedBlock(b, rewards)
		if err != nil || written != want {
			t.Fatalf("WriteMaturedBlock #%d: written=%v, %v; want %v", i+1, written, err, want)
		}
		when := "after matured write #" + strconv.Itoa(i+1)
		expectFields(t, when, r.formatKey("miners", "x"), map[string]string{"immature": "0", "balance": "2000000000"})
		expectFields(t, when, r.formatKey("miners", "y"), map[string]string{"immature": "0", "balance": "1000000000"})
		expectFields(t, when, r.formatKey("finances"), map[string]string{"immature": "0", "balance": "3000000000", "totalMined": "3000000000"})
		if n := r.client.ZCard(ctx, r.formatKey("blocks", "matured")).Val(); n != 1 {
			t.Errorf("%s: matured blocks = %d, want 1", when, n)
		}
		if n := r.client.ZCard(ctx, r.formatKey("credits", "all")).Val(); n != 1 {
			t.Errorf("%s: credit log entries = %d, want 1", when, n)
		}
	}
}

func TestOrphanIsWrittenOnce(t *testing.T) {
	reset()
	writeRound(t)
	candidates, _ := r.GetCandidates(1001)
	candidates[0].Orphan = true
	for i, want := range []int{1, 0} {
		moved, err := r.WritePendingOrphans(candidates)
		if err != nil || moved != want {
			t.Fatalf("WritePendingOrphans #%d: moved=%d, %v; want %d", i+1, moved, err, want)
		}
		if n := r.client.ZCard(ctx, r.formatKey("blocks", "immature")).Val(); n != 1 {
			t.Errorf("Immature blocks after #%d = %d, want 1", i+1, n)
		}
	}

	reset()
	orphan := immatureRound(t)
	orphan.Orphan = true
	for i, want := range []bool{true, false} {
		written, err := r.WriteOrphan(orphan)
		if err != nil || written != want {
			t.Fatalf("WriteOrphan #%d: written=%v, %v; want %v", i+1, written, err, want)
		}
		when := "after orphan write #" + strconv.Itoa(i+1)
		expectFields(t, when, r.formatKey("miners", "x"), map[string]string{"immature": "0", "balance": ""})
		expectFields(t, when, r.formatKey("finances"), map[string]string{"immature": "0", "balance": ""})
		if n := r.client.ZCard(ctx, r.formatKey("blocks", "matured")).Val(); n != 1 {
			t.Errorf("%s: matured blocks = %d, want 1", when, n)
		}
	}
}

// The unlocker stops when a write fails. When only the answer was lost, the block was written, and
// handing it in again after the restart must not credit it once more.
func TestBlockWrittenBehindALostAnswerIsNotWrittenAgain(t *testing.T) {
	reset()
	writeRound(t)
	candidates, _ := r.GetCandidates(1001)
	block := candidates[0]
	block.Hash = "0xhash"
	block.Reward = new(big.Int).Mul(big.NewInt(3), big.NewInt(1e18))
	rewards := map[string]int64{"x": 2000000000, "y": 1000000000}

	c := faultyClient(t, &redistest.Faults{Lose: map[string]int{redistest.Exec: 1}})
	if written, err := c.WriteImmatureBlock(block, rewards); err == nil || written {
		t.Fatalf("WriteImmatureBlock with a lost answer: written=%v, %v; want an error", written, err)
	}
	if written, err := c.WriteImmatureBlock(block, rewards); err != nil || written {
		t.Fatalf("WriteImmatureBlock again: written=%v, %v; want it left alone", written, err)
	}
	expectFields(t, "immature", r.formatKey("miners", "x"), map[string]string{"immature": "2000000000"})
	expectFields(t, "immature", r.formatKey("finances"), map[string]string{"immature": "3000000000"})

	immature, _ := r.GetImmatureBlocks(1001)
	if len(immature) != 1 {
		t.Fatalf("Immature blocks = %d, want 1", len(immature))
	}
	b := immature[0]
	b.Reward = block.Reward
	c = faultyClient(t, &redistest.Faults{Lose: map[string]int{redistest.Exec: 1}})
	if written, err := c.WriteMaturedBlock(b, rewards); err == nil || written {
		t.Fatalf("WriteMaturedBlock with a lost answer: written=%v, %v; want an error", written, err)
	}
	if written, err := c.WriteMaturedBlock(b, rewards); err != nil || written {
		t.Fatalf("WriteMaturedBlock again: written=%v, %v; want it left alone", written, err)
	}
	expectFields(t, "matured", r.formatKey("miners", "x"), map[string]string{"immature": "0", "balance": "2000000000"})
	expectFields(t, "matured", r.formatKey("miners", "y"), map[string]string{"immature": "0", "balance": "1000000000"})
	expectFields(t, "matured", r.formatKey("finances"), map[string]string{"immature": "0", "balance": "3000000000", "totalMined": "3000000000"})
}

// A write that does not reach Redis leaves the block where it was, to be written in the next round.
func TestBlockWriteThatDoesNotReachRedisLeavesTheBlock(t *testing.T) {
	reset()
	b := immatureRound(t)
	rewards := map[string]int64{"x": 2000000000, "y": 1000000000}
	c := faultyClient(t, &redistest.Faults{Refuse: map[string]int{redistest.Exec: 1}})
	if written, err := c.WriteMaturedBlock(b, rewards); err == nil || written {
		t.Fatalf("WriteMaturedBlock that did not reach Redis: written=%v, %v; want an error", written, err)
	}
	expectFields(t, "refused", r.formatKey("miners", "x"), map[string]string{"immature": "2000000000", "balance": ""})
	if n := r.client.ZCard(ctx, r.formatKey("blocks", "immature")).Val(); n != 1 {
		t.Fatalf("Immature blocks = %d, want the block still there", n)
	}
	if written, err := c.WriteMaturedBlock(b, rewards); err != nil || !written {
		t.Fatalf("WriteMaturedBlock again: written=%v, %v; want it written", written, err)
	}
	expectFields(t, "written", r.formatKey("miners", "x"), map[string]string{"immature": "0", "balance": "2000000000"})
}

// A proxy adds a found block to the candidates between the unlocker's look at its candidate and its
// write. Redis drops that write, and the unlocker takes the look again and writes.
func TestBlockWriteIsTriedAgainWhenTheListChanges(t *testing.T) {
	reset()
	writeRound(t)
	candidates, _ := r.GetCandidates(1001)
	block := candidates[0]
	block.Hash = "0xhash"
	block.Reward = new(big.Int).Mul(big.NewInt(3), big.NewInt(1e18))

	f := &redistest.Faults{Before: func() {
		r.client.ZAdd(ctx, r.formatKey("blocks", "candidates"), redis.Z{Score: 1005, Member: "0xc:0xpow2:0xmix2:1:5000:10"})
	}}
	c := faultyClient(t, f)
	written, err := c.WriteImmatureBlock(block, map[string]int64{"x": 2000000000, "y": 1000000000})
	if err != nil || !written {
		t.Fatalf("WriteImmatureBlock: written=%v, %v; want it written at the second try", written, err)
	}
	if sent := f.Sent(redistest.Exec); sent != 2 {
		t.Fatalf("the transaction was sent %d times, want 2: dropped once, then written", sent)
	}
	expectFields(t, "after", r.formatKey("miners", "x"), map[string]string{"immature": "2000000000"})
	expectFields(t, "after", r.formatKey("finances"), map[string]string{"immature": "3000000000"})
	left := r.client.ZRange(ctx, r.formatKey("blocks", "candidates"), 0, -1).Val()
	if len(left) != 1 || !strings.HasPrefix(left[0], "0xc:") {
		t.Errorf("Candidates = %v, want only the block that was added meanwhile", left)
	}
}

// Two unlockers that read the same immature block and write it at the same moment credit it once.
func TestTwoUnlockersCreditABlockOnce(t *testing.T) {
	second := NewRedisClient(&Config{Endpoint: "127.0.0.1:6379"}, prefix)
	defer second.client.Close()
	rewards := map[string]int64{"x": 2000000000, "y": 1000000000}

	for round := 0; round < 40; round++ {
		reset()
		b := immatureRound(t)
		copyOfB := *b

		var wg sync.WaitGroup
		results := make([]bool, 2)
		errs := make([]error, 2)
		start := make(chan struct{})
		for i, client := range []*RedisClient{r, second} {
			block := b
			if i == 1 {
				block = &copyOfB
			}
			wg.Add(1)
			go func(i int, client *RedisClient, block *BlockData) {
				defer wg.Done()
				<-start
				results[i], errs[i] = client.WriteMaturedBlock(block, rewards)
			}(i, client, block)
		}
		close(start)
		wg.Wait()

		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("round %d: errors %v, %v", round, errs[0], errs[1])
		}
		if results[0] == results[1] {
			t.Fatalf("round %d: written by both or by neither (%v, %v)", round, results[0], results[1])
		}
		when := "round " + strconv.Itoa(round)
		expectFields(t, when, r.formatKey("miners", "x"), map[string]string{"immature": "0", "balance": "2000000000"})
		expectFields(t, when, r.formatKey("miners", "y"), map[string]string{"immature": "0", "balance": "1000000000"})
		expectFields(t, when, r.formatKey("finances"), map[string]string{"immature": "0", "balance": "3000000000", "totalMined": "3000000000"})
		if t.Failed() {
			return
		}
	}
}

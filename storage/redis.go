package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/virbicoin/vbc-pool/util"
)

// ctx is the context of every command: the callers have no deadline to pass,
// and a command waits for its reply (see NewRedisClient).
var ctx = context.Background()

type Config struct {
	Endpoint string `json:"endpoint"`
	Password string `json:"password"`
	Database int64  `json:"database"`
	PoolSize int    `json:"poolSize"`
	// Sentinel, when set, replaces Endpoint: the pool asks Redis Sentinel
	// where the master is and follows it through a failover.
	Sentinel *SentinelConfig `json:"sentinel,omitempty"`
}

type RedisClient struct {
	client *redis.Client
	prefix string
}

type BlockData struct {
	Height         int64    `json:"height"`
	Timestamp      int64    `json:"timestamp"`
	Difficulty     int64    `json:"difficulty"`
	TotalShares    int64    `json:"shares"`
	Uncle          bool     `json:"uncle"`
	UncleHeight    int64    `json:"uncleHeight"`
	Orphan         bool     `json:"orphan"`
	Hash           string   `json:"hash"`
	Nonce          string   `json:"-"`
	PowHash        string   `json:"-"`
	MixDigest      string   `json:"-"`
	Reward         *big.Int `json:"-"`
	ExtraReward    *big.Int `json:"-"`
	ImmatureReward string   `json:"-"`
	RewardString   string   `json:"reward"`
	RoundHeight    int64    `json:"-"`
	candidateKey   string
	immatureKey    string
}

func (b *BlockData) RewardInShannon() int64 {
	reward := new(big.Int).Div(b.Reward, util.Shannon)
	return reward.Int64()
}

func (b *BlockData) serializeHash() string {
	if len(b.Hash) > 0 {
		return b.Hash
	} else {
		return "0x0"
	}
}

func (b *BlockData) RoundKey() string {
	return join(b.RoundHeight, b.Hash)
}

func (b *BlockData) key() string {
	return join(b.UncleHeight, b.Orphan, b.Nonce, b.serializeHash(), b.Timestamp, b.Difficulty, b.TotalShares, b.Reward)
}

type Miner struct {
	LastBeat  int64 `json:"lastBeat"`
	HR        int64 `json:"hr"`
	Offline   bool  `json:"offline"`
	startedAt int64
}

type Worker struct {
	Miner
	TotalHR int64 `json:"hr2"`
}

func NewRedisClient(cfg *Config, prefix string) *RedisClient {
	opt := &redis.Options{
		Addr:     cfg.Endpoint,
		Password: cfg.Password,
		DB:       int(cfg.Database),
		PoolSize: cfg.PoolSize,
		// Three settings keep what redis.v3, the client this one replaced, did.
		// A command is sent once. go-redis sends it again after a lost reply,
		// and when the first one had reached Redis, a share would be counted
		// twice and the share check would call a valid share a duplicate. (The
		// writes of found blocks, credits and payouts do not depend on this:
		// sent again, they find what the first one wrote and change nothing.)
		// A command waits for its reply however long it takes, where go-redis
		// gives up after 5 seconds: a write that was given up may have run, and
		// its caller cannot tell. And it speaks RESP2, which every Redis version
		// speaks.
		MaxRetries:   -1,
		ReadTimeout:  -1,
		WriteTimeout: -1,
		Protocol:     2,
		// One dial per new connection, also as redis.v3 did. go-redis tries five times by
		// default, each attempt up to the 5-second DialTimeout, so with a Redis host that does
		// not answer at all every command waited 25 seconds instead of 5 before it failed.
		DialerRetries: 1,
	}
	if cfg.Sentinel != nil {
		return &RedisClient{client: newFailoverClient(cfg.Sentinel, opt), prefix: prefix}
	}
	return &RedisClient{client: redis.NewClient(opt), prefix: prefix}
}

func (r *RedisClient) Client() *redis.Client {
	return r.client
}

func (r *RedisClient) Check() (string, error) {
	return r.client.Ping(ctx).Result()
}

func (r *RedisClient) BgSave() (string, error) {
	return r.client.BgSave(ctx).Result()
}

// Always returns list of addresses. If Redis fails it will return empty list.
func (r *RedisClient) GetBlacklist() ([]string, error) {
	cmd := r.client.SMembers(ctx, r.formatKey("blacklist"))
	if cmd.Err() != nil {
		return []string{}, cmd.Err()
	}
	return cmd.Val(), nil
}

// Always returns list of IPs. If Redis fails it will return empty list.
func (r *RedisClient) GetWhitelist() ([]string, error) {
	cmd := r.client.SMembers(ctx, r.formatKey("whitelist"))
	if cmd.Err() != nil {
		return []string{}, cmd.Err()
	}
	return cmd.Val(), nil
}

func (r *RedisClient) WriteNodeState(id string, height uint64, diff *big.Int) error {
	now := util.MakeTimestamp() / 1000

	// Retry logic for transient errors
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		_, err = r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
			tx.HSet(ctx, r.formatKey("nodes"), join(id, "name"), id)
			tx.HSet(ctx, r.formatKey("nodes"), join(id, "height"), strconv.FormatUint(height, 10))
			tx.HSet(ctx, r.formatKey("nodes"), join(id, "difficulty"), diff.String())
			tx.HSet(ctx, r.formatKey("nodes"), join(id, "lastBeat"), strconv.FormatInt(now, 10))
			return nil
		})

		if err == nil {
			return nil
		}

		// Log error but don't reconnect - let Redis client handle reconnections
		if attempt < 2 {
			fmt.Printf("[Redis] WriteNodeState error on attempt %d: %v, retrying...\n", attempt+1, err)
			time.Sleep(time.Duration(attempt+1) * time.Second)
		}
	}

	return err
}

// nodeStateMaxAge is how long, in seconds, a proxy's state counts after its last write (a proxy
// writes it every stateUpdateInterval, a few seconds). The state of an instance that stopped or was
// renamed stays in the hash, and the website reads the height of whichever node comes first.
const nodeStateMaxAge = 10 * 60

// GetNodeStates gives the state of every proxy that wrote it in the last nodeStateMaxAge.
func (r *RedisClient) GetNodeStates() ([]map[string]interface{}, error) {
	cmd := r.client.HGetAll(ctx, r.formatKey("nodes"))
	if cmd.Err() != nil {
		return nil, cmd.Err()
	}
	m := make(map[string]map[string]interface{})
	for key, value := range cmd.Val() {
		parts := strings.Split(key, ":")
		if val, ok := m[parts[0]]; ok {
			val[parts[1]] = value
		} else {
			node := make(map[string]interface{})
			node[parts[1]] = value
			m[parts[0]] = node
		}
	}
	now := util.MakeTimestamp() / 1000
	v := make([]map[string]interface{}, 0, len(m))
	for _, node := range m {
		beat, _ := node["lastBeat"].(string)
		if at, err := strconv.ParseInt(beat, 10, 64); err != nil || now-at > nodeStateMaxAge {
			continue
		}
		v = append(v, node)
	}
	return v, nil
}

func (r *RedisClient) checkPoWExist(height uint64, params []string) (bool, error) {
	// Sweep PoW backlog for previous blocks, we have 3 templates back in RAM
	r.client.ZRemRangeByScore(ctx, r.formatKey("pow"), "-inf", fmt.Sprint("(", height-8))
	val, err := r.client.ZAdd(ctx, r.formatKey("pow"), redis.Z{Score: float64(height), Member: strings.Join(params, ":")}).Result()
	return val == 0, err
}

func (r *RedisClient) WriteShare(login, id string, params []string, diff int64, height uint64, window time.Duration) (bool, error) {
	exist, err := r.checkPoWExist(height, params)
	if err != nil {
		return false, err
	}
	// Duplicate share, (nonce, powHash, mixDigest) pair exist
	if exist {
		return true, nil
	}

	ms := util.MakeTimestamp()
	ts := ms / 1000

	_, err = r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		r.writeShare(tx, ms, ts, login, id, diff, window)
		tx.HIncrBy(ctx, r.formatKey("stats"), "roundShares", diff)
		return nil
	})
	return false, err
}

// writeBlockScript records a found block in one step: the check that its solution is new, the
// finder's share, the end of the round and the block's entry in the candidates. It answers 1, or 0
// for a solution it already knows, which changes nothing.
//
// These used to be three requests: the check, a transaction that closed the round, and the entry in
// the candidates. A proxy that stopped between the last two, or lost Redis there, left a round that
// was closed with no block to credit it to: the block's reward stayed in the pool's account and
// nobody was credited. After a lost reply the block could not be written again either, because
// the check already knew its solution.
//
// The round's total is added up by Redis itself (INCRBY on a counter that the script removes again),
// not by Lua, whose numbers are floating point and exact only up to 2^53.
//
// KEYS: 1 pow, 2 shares:roundCurrent, 3 the round's shares, 4 hashrate, 5 hashrate:<login>,
// 6 miners:<login>, 7 stats, 8 finders, 9 blocks:candidates, 10 the counter.
// ARGV: 1 height, 2 the bound below which known solutions are swept, 3 nonce:powHash:mixDigest,
// 4 login, 5 the share's difficulty, 6 the entry in hashrate, 7 the entry in hashrate:<login>,
// 8 the lifetime of hashrate:<login> in seconds, 9 the time, 10 the block's difficulty.
var writeBlockScript = redis.NewScript(`
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', ARGV[2])
if redis.call('ZADD', KEYS[1], ARGV[1], ARGV[3]) == 0 then
	return 0
end
redis.call('HINCRBY', KEYS[2], ARGV[4], ARGV[5])
redis.call('ZADD', KEYS[4], ARGV[9], ARGV[6])
redis.call('ZADD', KEYS[5], ARGV[9], ARGV[7])
redis.call('EXPIRE', KEYS[5], ARGV[8])
redis.call('HSET', KEYS[6], 'lastShare', ARGV[9])
redis.call('HSET', KEYS[7], 'lastBlockFound', ARGV[9])
redis.call('HDEL', KEYS[7], 'roundShares')
redis.call('ZINCRBY', KEYS[8], 1, ARGV[4])
redis.call('HINCRBY', KEYS[6], 'blocksFound', 1)
redis.call('RENAME', KEYS[2], KEYS[3])
redis.call('DEL', KEYS[10])
for _, shares in ipairs(redis.call('HVALS', KEYS[3])) do
	if string.find(shares, '^%d+$') then
		redis.call('INCRBY', KEYS[10], shares)
	end
end
local total = redis.call('GET', KEYS[10]) or '0'
redis.call('DEL', KEYS[10])
redis.call('ZADD', KEYS[9], ARGV[1], ARGV[3] .. ':' .. ARGV[9] .. ':' .. ARGV[10] .. ':' .. total)
return 1
`)

// WriteBlock records a block that the node took: the finder's share, the end of the round and the
// candidate that the unlocker credits the round to, all or nothing (writeBlockScript). It tells
// whether the solution was already known, in which case nothing is written. So after an error the
// same block can be written again: when the first try did reach Redis, the second finds the
// solution known.
func (r *RedisClient) WriteBlock(login, id string, params []string, diff, roundDiff int64, height uint64, window time.Duration) (bool, error) {
	ms := util.MakeTimestamp()
	ts := ms / 1000
	keys := []string{
		r.formatKey("pow"),
		r.formatKey("shares", "roundCurrent"),
		r.formatRound(int64(height), params[0]),
		r.formatKey("hashrate"),
		r.formatKey("hashrate", login),
		r.formatKey("miners", login),
		r.formatKey("stats"),
		r.formatKey("finders"),
		r.formatKey("blocks", "candidates"),
		r.formatKey("shares", "roundTotal"),
	}
	written, err := writeBlockScript.Run(ctx, r.client, keys,
		strconv.FormatUint(height, 10), fmt.Sprint("(", height-8), strings.Join(params, ":"),
		login, diff, join(diff, login, id, ms), join(diff, id, ms), expireSeconds(window), ts, roundDiff,
	).Int()
	if err != nil {
		return false, err
	}
	return written == 0, nil
}

// expireSeconds is the lifetime the client's Expire sends for d: whole seconds, and one second for
// anything shorter that is not zero.
func expireSeconds(d time.Duration) int64 {
	if d > 0 && d < time.Second {
		return 1
	}
	return int64(d / time.Second)
}

func (r *RedisClient) writeShare(tx redis.Pipeliner, ms, ts int64, login, id string, diff int64, expire time.Duration) {
	tx.HIncrBy(ctx, r.formatKey("shares", "roundCurrent"), login, diff)
	tx.ZAdd(ctx, r.formatKey("hashrate"), redis.Z{Score: float64(ts), Member: join(diff, login, id, ms)})
	tx.ZAdd(ctx, r.formatKey("hashrate", login), redis.Z{Score: float64(ts), Member: join(diff, id, ms)})
	tx.Expire(ctx, r.formatKey("hashrate", login), expire) // Will delete hashrates for miners that gone
	tx.HSet(ctx, r.formatKey("miners", login), "lastShare", strconv.FormatInt(ts, 10))
}

func (r *RedisClient) formatKey(args ...interface{}) string {
	return join(r.prefix, join(args...))
}

func (r *RedisClient) formatRound(height int64, nonce string) string {
	return r.formatKey("shares", "round"+strconv.FormatInt(height, 10), nonce)
}

func join(args ...interface{}) string {
	s := make([]string, len(args))
	for i, v := range args {
		switch val := v.(type) {
		case string:
			s[i] = val
		case int64:
			s[i] = strconv.FormatInt(val, 10)
		case uint64:
			s[i] = strconv.FormatUint(val, 10)
		case float64:
			s[i] = strconv.FormatFloat(val, 'f', 0, 64)
		case bool:
			if val {
				s[i] = "1"
			} else {
				s[i] = "0"
			}
		case *big.Int:
			if val != nil {
				s[i] = val.String()
			} else {
				s[i] = "0"
			}
		default:
			panic("Invalid type specified for conversion")
		}
	}
	return strings.Join(s, ":")
}

func (r *RedisClient) GetCandidates(maxHeight int64) ([]*BlockData, error) {
	option := redis.ZRangeBy{Min: "0", Max: strconv.FormatInt(maxHeight, 10)}
	cmd := r.client.ZRangeByScoreWithScores(ctx, r.formatKey("blocks", "candidates"), &option)
	if cmd.Err() != nil {
		return nil, cmd.Err()
	}
	return convertCandidateResults(cmd), nil
}

func (r *RedisClient) GetImmatureBlocks(maxHeight int64) ([]*BlockData, error) {
	option := redis.ZRangeBy{Min: "0", Max: strconv.FormatInt(maxHeight, 10)}
	cmd := r.client.ZRangeByScoreWithScores(ctx, r.formatKey("blocks", "immature"), &option)
	if cmd.Err() != nil {
		return nil, cmd.Err()
	}
	return convertBlockResults(cmd), nil
}

func (r *RedisClient) GetRoundShares(height int64, nonce string) (map[string]int64, error) {
	result := make(map[string]int64)
	cmd := r.client.HGetAll(ctx, r.formatRound(height, nonce))
	if cmd.Err() != nil {
		return nil, cmd.Err()
	}
	sharesMap, _ := cmd.Result()
	for login, v := range sharesMap {
		n, _ := strconv.ParseInt(v, 10, 64)
		result[login] = n
	}
	return result, nil
}

func (r *RedisClient) GetPayees() ([]string, error) {
	payees := make(map[string]struct{})
	var result []string
	var c uint64

	for {
		var keys []string
		var err error
		keys, c, err = r.client.Scan(ctx, c, r.formatKey("miners", "*"), 100).Result()
		if err != nil {
			return nil, err
		}
		for _, row := range keys {
			login := strings.Split(row, ":")[2]
			payees[login] = struct{}{}
		}
		if c == 0 {
			break
		}
	}
	for login := range payees {
		result = append(result, login)
	}
	return result, nil
}

func (r *RedisClient) GetBalance(login string) (int64, error) {
	cmd := r.client.HGet(ctx, r.formatKey("miners", login), "balance")
	if errors.Is(cmd.Err(), redis.Nil) {
		return 0, nil
	} else if cmd.Err() != nil {
		return 0, cmd.Err()
	}
	return cmd.Int64()
}

func (r *RedisClient) UnlockPayouts() error {
	key := r.formatKey("payments", "lock")
	_, err := r.client.Del(ctx, key).Result()
	return err
}

func (r *RedisClient) IsPayoutsLocked() (bool, error) {
	_, err := r.client.Get(ctx, r.formatKey("payments", "lock")).Result()
	if errors.Is(err, redis.Nil) {
		return false, nil
	} else if err != nil {
		return false, err
	} else {
		return true, nil
	}
}

type PendingPayment struct {
	Timestamp int64  `json:"timestamp"`
	Amount    int64  `json:"amount"`
	Address   string `json:"login"`
}

// GetPendingPayments lists the payments that were debited and are not written as paid. An error
// used to read as an empty list, that is as "nothing is pending".
func (r *RedisClient) GetPendingPayments() ([]*PendingPayment, error) {
	raw, err := r.client.ZRevRangeWithScores(ctx, r.formatKey("payments", "pending"), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	var result []*PendingPayment
	for _, v := range raw {
		// timestamp -> "address:amount"
		payment := PendingPayment{}
		payment.Timestamp = int64(v.Score)
		fields := strings.Split(v.Member.(string), ":")
		payment.Address = fields[0]
		if len(fields) > 1 {
			payment.Amount, _ = strconv.ParseInt(fields[1], 10, 64)
		}
		result = append(result, &payment)
	}
	return result, nil
}

// Payout is the payout that is under way. There is one at a time: the next one begins when this one
// is finished (its transaction is mined) or cancelled.
type Payout struct {
	Login  string
	Amount int64  // in Shannon
	Nonce  uint64 // of the pool account, in the signed transaction
	TxHash string
	Raw    string // the signed transaction, as a node takes it
	// When the balance was debited, and when a node last took the transaction (0 until one has), in
	// Unix seconds.
	Debited int64
	Sent    int64
}

func (p *Payout) pendingRow() string {
	return join(p.Login, p.Amount)
}

// A payout is written in steps, each of them one script that Redis runs whole or not at all:
//
//	BeginPayout   balance -> pending, with the signed transaction, before anything is sent
//	FinishPayout  pending -> paid, when the transaction is mined and has not failed
//	CancelPayout  pending -> balance, when the transaction failed or can never be mined
//
// In between, the record under payments:sending says what was signed for whom, so a payer that
// starts in the middle goes on with that same transaction: sent twice, it is still one transfer.
// The debit used to be three writes (lock, balance, paid) with the transaction sent in between,
// and a payer that stopped there left a debit without knowing whether a transaction went out.
//
// payments:lock and the row in payments:pending are kept as they were, for the pages and for an
// older version of the payer, which does not start while it finds them.
var (
	// KEYS: lock, the miner, finances, pending payments, the record
	// ARGV: login, amount, time, nonce, tx hash, signed transaction
	beginPayoutScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 or redis.call('EXISTS', KEYS[5]) == 1 then
	return 0
end
if redis.call('HINCRBY', KEYS[2], 'balance', '-' .. ARGV[2]) < 0 then
	redis.call('HINCRBY', KEYS[2], 'balance', ARGV[2])
	return -1
end
redis.call('SET', KEYS[1], ARGV[1] .. ':' .. ARGV[2])
redis.call('HINCRBY', KEYS[2], 'pending', ARGV[2])
redis.call('HINCRBY', KEYS[3], 'balance', '-' .. ARGV[2])
redis.call('HINCRBY', KEYS[3], 'pending', ARGV[2])
redis.call('ZADD', KEYS[4], ARGV[3], ARGV[1] .. ':' .. ARGV[2])
redis.call('HMSET', KEYS[5], 'login', ARGV[1], 'amount', ARGV[2], 'nonce', ARGV[4], 'tx', ARGV[5], 'raw', ARGV[6], 'debited', ARGV[3])
return 1
`)

	// samePayout leaves a script when the record is not the payout it was called for: it was
	// finished or cancelled before.
	samePayout = `
if redis.call('HGET', KEYS[1], 'tx') ~= ARGV[3] or redis.call('HGET', KEYS[1], 'login') ~= ARGV[1] or redis.call('HGET', KEYS[1], 'amount') ~= ARGV[2] then
	return 0
end
`

	// KEYS: the record; ARGV: login, amount, tx hash, time
	markPayoutSentScript = redis.NewScript(samePayout + `
redis.call('HSET', KEYS[1], 'sent', ARGV[4])
return 1
`)

	// KEYS: the record, the miner, finances, pending payments, lock, all payments, the miner's payments
	// ARGV: login, amount, tx hash, time
	finishPayoutScript = redis.NewScript(samePayout + `
redis.call('HINCRBY', KEYS[2], 'pending', '-' .. ARGV[2])
redis.call('HINCRBY', KEYS[2], 'paid', ARGV[2])
redis.call('HINCRBY', KEYS[3], 'pending', '-' .. ARGV[2])
redis.call('HINCRBY', KEYS[3], 'paid', ARGV[2])
redis.call('ZADD', KEYS[6], ARGV[4], ARGV[3] .. ':' .. ARGV[1] .. ':' .. ARGV[2])
redis.call('ZADD', KEYS[7], ARGV[4], ARGV[3] .. ':' .. ARGV[2])
redis.call('ZREM', KEYS[4], ARGV[1] .. ':' .. ARGV[2])
redis.call('DEL', KEYS[1], KEYS[5])
return 1
`)

	// KEYS: the record, the miner, finances, pending payments, lock
	// ARGV: login, amount, tx hash
	cancelPayoutScript = redis.NewScript(samePayout + `
redis.call('HINCRBY', KEYS[2], 'balance', ARGV[2])
redis.call('HINCRBY', KEYS[2], 'pending', '-' .. ARGV[2])
redis.call('HINCRBY', KEYS[3], 'balance', ARGV[2])
redis.call('HINCRBY', KEYS[3], 'pending', '-' .. ARGV[2])
redis.call('ZREM', KEYS[4], ARGV[1] .. ':' .. ARGV[2])
redis.call('DEL', KEYS[1], KEYS[5])
return 1
`)
)

var (
	// ErrPayoutUnderWay: a payout is recorded as under way, or payouts are locked.
	ErrPayoutUnderWay = errors.New("a payout is under way, or payouts are locked")
	// ErrBalanceTooSmall: the miner's balance does not cover the payout.
	ErrBalanceTooSmall = errors.New("the balance is smaller than the payout")
)

func (r *RedisClient) payoutKeys(p *Payout) []string {
	return []string{
		r.formatKey("payments", "sending"), r.formatKey("miners", p.Login), r.formatKey("finances"),
		r.formatKey("payments", "pending"), r.formatKey("payments", "lock"),
		r.formatKey("payments", "all"), r.formatKey("payments", p.Login),
	}
}

// BeginPayout moves p.Amount from the miner's balance to pending, locks payouts and keeps the signed
// transaction. It refuses with ErrPayoutUnderWay while another payout is recorded or payouts are
// locked, and with ErrBalanceTooSmall when the balance does not cover the amount, so a second payer
// that runs by mistake cannot debit a miner again.
func (r *RedisClient) BeginPayout(p *Payout) error {
	if p.Amount <= 0 {
		return fmt.Errorf("a payout of %d Shannon", p.Amount)
	}
	p.Debited = util.MakeTimestamp() / 1000
	keys := r.payoutKeys(p)
	result, err := beginPayoutScript.Run(ctx, r.client, []string{keys[4], keys[1], keys[2], keys[3], keys[0]},
		p.Login, p.Amount, p.Debited, p.Nonce, p.TxHash, p.Raw).Int()
	switch {
	case err != nil:
		return err
	case result == 0:
		return ErrPayoutUnderWay
	case result < 0:
		return ErrBalanceTooSmall
	}
	return nil
}

// GetPayout gives the payout that is under way, or nil.
func (r *RedisClient) GetPayout() (*Payout, error) {
	fields, err := r.client.HGetAll(ctx, r.formatKey("payments", "sending")).Result()
	if err != nil || len(fields) == 0 {
		return nil, err
	}
	p := &Payout{Login: fields["login"], TxHash: fields["tx"], Raw: fields["raw"]}
	var errAmount, errNonce, errDebited error
	p.Amount, errAmount = strconv.ParseInt(fields["amount"], 10, 64)
	p.Nonce, errNonce = strconv.ParseUint(fields["nonce"], 10, 64)
	p.Debited, errDebited = strconv.ParseInt(fields["debited"], 10, 64)
	if sent, ok := fields["sent"]; ok {
		p.Sent, _ = strconv.ParseInt(sent, 10, 64)
	}
	if p.Login == "" || p.TxHash == "" || p.Raw == "" || p.Amount <= 0 || errAmount != nil || errNonce != nil || errDebited != nil {
		return nil, fmt.Errorf("the record of the payout under way cannot be read: %d fields, login %q, amount %q, nonce %q, tx %q",
			len(fields), fields["login"], fields["amount"], fields["nonce"], fields["tx"])
	}
	return p, nil
}

// MarkPayoutSent notes that a node has taken the payout's transaction now.
func (r *RedisClient) MarkPayoutSent(p *Payout) error {
	p.Sent = util.MakeTimestamp() / 1000
	return markPayoutSentScript.Run(ctx, r.client, r.payoutKeys(p)[:1], p.Login, p.Amount, p.TxHash, p.Sent).Err()
}

// FinishPayout writes the payout as paid: pending becomes paid, the payment is listed, and payouts
// are unlocked. It tells whether it did: not when the record is no longer this payout, which was
// finished or cancelled before, so a payout is written as paid once however often this is called.
func (r *RedisClient) FinishPayout(p *Payout) (bool, error) {
	ts := util.MakeTimestamp() / 1000
	done, err := finishPayoutScript.Run(ctx, r.client, r.payoutKeys(p), p.Login, p.Amount, p.TxHash, ts).Int()
	return done == 1, err
}

// CancelPayout gives the payout's amount back to the miner's balance and unlocks payouts, for a
// transaction that failed or can never be mined. It tells whether it did, as FinishPayout does.
func (r *RedisClient) CancelPayout(p *Payout) (bool, error) {
	done, err := cancelPayoutScript.Run(ctx, r.client, r.payoutKeys(p)[:5], p.Login, p.Amount, p.TxHash).Int()
	return done == 1, err
}

// RollbackBalance credits a pending payment of an older version back, which left no record of a
// transaction (see CancelPayout for the others).
func (r *RedisClient) RollbackBalance(login string, amount int64) error {
	_, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.HIncrBy(ctx, r.formatKey("miners", login), "balance", amount)
		tx.HIncrBy(ctx, r.formatKey("miners", login), "pending", (amount * -1))
		tx.HIncrBy(ctx, r.formatKey("finances"), "balance", amount)
		tx.HIncrBy(ctx, r.formatKey("finances"), "pending", (amount * -1))
		tx.ZRem(ctx, r.formatKey("payments", "pending"), join(login, amount))
		return nil
	})
	return err
}

// maxBlockWriteAttempts is how often a write that depends on a block's entry is tried when the list
// of blocks changes between the look at the entry and the write: a proxy adds a found block to the
// candidates, or a second unlocker moves a block on.
const maxBlockWriteAttempts = 5

// writeBlockOnce runs a transaction only while member is still in the sorted set list, and tells
// whether it ran. A block's entry in its list (candidates, immature) is the record that it is still
// to be written; the transaction removes it together with what it credits, so a block is credited
// once however often it is handed in: after a restart in the middle of a round, after an answer
// that was lost on the way back, and when a second unlocker runs by mistake. It used to be
// written, and its round credited, each time.
//
// The look at the entry and the transaction see the same state: Redis drops the transaction when
// the list or one of the keys in watch has changed in between, and the look is taken again. fill
// reads what the transaction needs and gives its commands.
func (r *RedisClient) writeBlockOnce(list, member string, watch []string, fill func(w *redis.Tx) (func(tx redis.Pipeliner), error)) (bool, error) {
	keys := append([]string{list}, watch...)
	for attempt := 1; ; attempt++ {
		written := false
		err := r.client.Watch(ctx, func(w *redis.Tx) error {
			err := w.ZScore(ctx, list, member).Err()
			if errors.Is(err, redis.Nil) {
				return nil
			}
			if err != nil {
				return err
			}
			commands, err := fill(w)
			if err != nil {
				return err
			}
			_, err = w.TxPipelined(ctx, func(tx redis.Pipeliner) error {
				commands(tx)
				return nil
			})
			written = err == nil
			return err
		}, keys...)
		if errors.Is(err, redis.TxFailedErr) && attempt < maxBlockWriteAttempts {
			continue
		}
		return written, err
	}
}

// WriteImmatureBlock moves a candidate to the immature blocks and credits its round as immature. It
// tells whether it did: not when the candidate is no longer there (see writeBlockOnce).
func (r *RedisClient) WriteImmatureBlock(block *BlockData, roundRewards map[string]int64) (bool, error) {
	return r.writeBlockOnce(r.formatKey("blocks", "candidates"), block.candidateKey, nil, func(w *redis.Tx) (func(redis.Pipeliner), error) {
		return func(tx redis.Pipeliner) {
			r.writeImmatureBlock(tx, block)
			total := int64(0)
			for login, amount := range roundRewards {
				total += amount
				tx.HIncrBy(ctx, r.formatKey("miners", login), "immature", amount)
				tx.HSetNX(ctx, r.formatKey("credits", "immature", block.Height, block.Hash), login, strconv.FormatInt(amount, 10))
			}
			tx.HIncrBy(ctx, r.formatKey("finances"), "immature", total)
		}, nil
	})
}

// WriteMaturedBlock moves an immature block to the matured ones, takes back what its round was
// credited as immature and credits the round's rewards to the balances. It tells whether it did:
// not when the block is no longer immature (see writeBlockOnce).
func (r *RedisClient) WriteMaturedBlock(block *BlockData, roundRewards map[string]int64) (bool, error) {
	creditKey := r.formatKey("credits", "immature", block.RoundHeight, block.Hash)
	return r.writeBlockOnce(r.formatKey("blocks", "immature"), block.immatureKey, []string{creditKey}, func(w *redis.Tx) (func(redis.Pipeliner), error) {
		// Must decrement immatures using existing log entry
		immatureCredits, err := w.HGetAll(ctx, creditKey).Result()
		if err != nil {
			return nil, err
		}
		ts := util.MakeTimestamp() / 1000
		value := join(block.Hash, ts, block.Reward)

		return func(tx redis.Pipeliner) {
			r.writeMaturedBlock(tx, block)
			tx.ZAdd(ctx, r.formatKey("credits", "all"), redis.Z{Score: float64(block.Height), Member: value})

			// Decrement immature balances
			totalImmature := int64(0)
			for login, amountString := range immatureCredits {
				amount, _ := strconv.ParseInt(amountString, 10, 64)
				totalImmature += amount
				tx.HIncrBy(ctx, r.formatKey("miners", login), "immature", (amount * -1))
			}

			// Increment balances
			total := int64(0)
			for login, amount := range roundRewards {
				total += amount
				// NOTICE: Maybe expire round reward entry in 604800 (a week)?
				tx.HIncrBy(ctx, r.formatKey("miners", login), "balance", amount)
				tx.HSetNX(ctx, r.formatKey("credits", block.Height, block.Hash), login, strconv.FormatInt(amount, 10))
			}
			tx.Del(ctx, creditKey)
			tx.HIncrBy(ctx, r.formatKey("finances"), "balance", total)
			tx.HIncrBy(ctx, r.formatKey("finances"), "immature", (totalImmature * -1))
			tx.HSet(ctx, r.formatKey("finances"), "lastCreditHeight", strconv.FormatInt(block.Height, 10))
			tx.HSet(ctx, r.formatKey("finances"), "lastCreditHash", block.Hash)
			tx.HIncrBy(ctx, r.formatKey("finances"), "totalMined", block.RewardInShannon())
		}, nil
	})
}

// WriteOrphan moves an immature block that is not in the chain to the matured ones as an orphan and
// takes back what its round was credited as immature. It tells whether it did: not when the block
// is no longer immature (see writeBlockOnce).
func (r *RedisClient) WriteOrphan(block *BlockData) (bool, error) {
	creditKey := r.formatKey("credits", "immature", block.RoundHeight, block.Hash)
	return r.writeBlockOnce(r.formatKey("blocks", "immature"), block.immatureKey, []string{creditKey}, func(w *redis.Tx) (func(redis.Pipeliner), error) {
		// Must decrement immatures using existing log entry
		immatureCredits, err := w.HGetAll(ctx, creditKey).Result()
		if err != nil {
			return nil, err
		}
		return func(tx redis.Pipeliner) {
			r.writeMaturedBlock(tx, block)

			// Decrement immature balances
			totalImmature := int64(0)
			for login, amountString := range immatureCredits {
				amount, _ := strconv.ParseInt(amountString, 10, 64)
				totalImmature += amount
				tx.HIncrBy(ctx, r.formatKey("miners", login), "immature", (amount * -1))
			}
			tx.Del(ctx, creditKey)
			tx.HIncrBy(ctx, r.formatKey("finances"), "immature", (totalImmature * -1))
		}, nil
	})
}

// WritePendingOrphans moves the candidates that are not in the chain to the immature blocks, as
// orphans to look at once more when they are deep enough. It gives how many it moved: a candidate
// that is no longer there is left out (see writeBlockOnce).
func (r *RedisClient) WritePendingOrphans(blocks []*BlockData) (int, error) {
	moved := 0
	for _, block := range blocks {
		written, err := r.writeBlockOnce(r.formatKey("blocks", "candidates"), block.candidateKey, nil, func(w *redis.Tx) (func(redis.Pipeliner), error) {
			return func(tx redis.Pipeliner) {
				r.writeImmatureBlock(tx, block)
			}, nil
		})
		if err != nil {
			return moved, err
		}
		if written {
			moved++
		}
	}
	return moved, nil
}

func (r *RedisClient) writeImmatureBlock(tx redis.Pipeliner, block *BlockData) {
	// Redis 2.8.x returns "ERR source and destination objects are the same"
	if block.Height != block.RoundHeight {
		tx.Rename(ctx, r.formatRound(block.RoundHeight, block.Nonce), r.formatRound(block.Height, block.Nonce))
	}
	tx.ZRem(ctx, r.formatKey("blocks", "candidates"), block.candidateKey)
	tx.ZAdd(ctx, r.formatKey("blocks", "immature"), redis.Z{Score: float64(block.Height), Member: block.key()})
}

func (r *RedisClient) writeMaturedBlock(tx redis.Pipeliner, block *BlockData) {
	tx.Del(ctx, r.formatRound(block.RoundHeight, block.Nonce))
	tx.ZRem(ctx, r.formatKey("blocks", "immature"), block.immatureKey)
	tx.ZAdd(ctx, r.formatKey("blocks", "matured"), redis.Z{Score: float64(block.Height), Member: block.key()})
}

func (r *RedisClient) IsMinerExists(login string) (bool, error) {
	n, err := r.client.Exists(ctx, r.formatKey("miners", login)).Result()
	return n > 0, err
}

func (r *RedisClient) GetMinerStats(login string, maxPayments int64) (map[string]interface{}, error) {
	stats := make(map[string]interface{})

	cmds, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.HGetAll(ctx, r.formatKey("miners", login))
		tx.ZRevRangeWithScores(ctx, r.formatKey("payments", login), 0, maxPayments-1)
		tx.ZCard(ctx, r.formatKey("payments", login))
		tx.HGet(ctx, r.formatKey("shares", "roundCurrent"), login)
		return nil
	})

	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	} else {
		result, _ := cmds[0].(*redis.MapStringStringCmd).Result()
		stats["stats"] = convertStringMap(result)
		payments := convertPaymentsResults(cmds[1].(*redis.ZSliceCmd))
		stats["payments"] = payments
		stats["paymentsTotal"] = cmds[2].(*redis.IntCmd).Val()
		roundShares, _ := cmds[3].(*redis.StringCmd).Int64()
		stats["roundShares"] = roundShares
	}

	return stats, nil
}

// Try to convert all numeric strings to int64
func convertStringMap(m map[string]string) map[string]interface{} {
	result := make(map[string]interface{})
	var err error
	for k, v := range m {
		result[k], err = strconv.ParseInt(v, 10, 64)
		if err != nil {
			result[k] = v
		}
	}
	return result
}

// WARNING: Must run it periodically to flush out of window hashrate entries
func (r *RedisClient) FlushStaleStats(window, largeWindow time.Duration) (int64, error) {
	now := util.MakeTimestamp() / 1000
	max := fmt.Sprint("(", now-int64(window/time.Second))
	total, err := r.client.ZRemRangeByScore(ctx, r.formatKey("hashrate"), "-inf", max).Result()
	if err != nil {
		return total, err
	}

	var c uint64
	miners := make(map[string]struct{})
	max = fmt.Sprint("(", now-int64(largeWindow/time.Second))

	for {
		var keys []string
		var err error
		keys, c, err = r.client.Scan(ctx, c, r.formatKey("hashrate", "*"), 100).Result()
		if err != nil {
			return total, err
		}
		for _, row := range keys {
			login := strings.Split(row, ":")[2]
			if _, ok := miners[login]; !ok {
				n, err := r.client.ZRemRangeByScore(ctx, r.formatKey("hashrate", login), "-inf", max).Result()
				if err != nil {
					return total, err
				}
				miners[login] = struct{}{}
				total += n
			}
		}
		if c == 0 {
			break
		}
	}
	return total, nil
}

func (r *RedisClient) CollectStats(smallWindow time.Duration, maxBlocks, maxPayments int64) (map[string]interface{}, error) {
	window := int64(smallWindow / time.Second)
	stats := make(map[string]interface{})

	now := util.MakeTimestamp() / 1000

	cmds, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.ZRemRangeByScore(ctx, r.formatKey("hashrate"), "-inf", fmt.Sprint("(", now-window))
		tx.ZRangeWithScores(ctx, r.formatKey("hashrate"), 0, -1)
		tx.HGetAll(ctx, r.formatKey("stats"))
		tx.ZRevRangeWithScores(ctx, r.formatKey("blocks", "candidates"), 0, -1)
		tx.ZRevRangeWithScores(ctx, r.formatKey("blocks", "immature"), 0, -1)
		tx.ZRevRangeWithScores(ctx, r.formatKey("blocks", "matured"), 0, maxBlocks-1)
		tx.ZCard(ctx, r.formatKey("blocks", "candidates"))
		tx.ZCard(ctx, r.formatKey("blocks", "immature"))
		tx.ZCard(ctx, r.formatKey("blocks", "matured"))
		tx.ZCard(ctx, r.formatKey("payments", "all"))
		tx.ZRevRangeWithScores(ctx, r.formatKey("payments", "all"), 0, maxPayments-1)
		return nil
	})

	if err != nil {
		return nil, err
	}

	result, _ := cmds[2].(*redis.MapStringStringCmd).Result()
	stats["stats"] = convertStringMap(result)
	candidates := convertCandidateResults(cmds[3].(*redis.ZSliceCmd))
	stats["candidates"] = candidates
	stats["candidatesTotal"] = cmds[6].(*redis.IntCmd).Val()

	immature := convertBlockResults(cmds[4].(*redis.ZSliceCmd))
	stats["immature"] = immature
	stats["immatureTotal"] = cmds[7].(*redis.IntCmd).Val()

	matured := convertBlockResults(cmds[5].(*redis.ZSliceCmd))
	stats["matured"] = matured
	stats["maturedTotal"] = cmds[8].(*redis.IntCmd).Val()

	payments := convertPaymentsResults(cmds[10].(*redis.ZSliceCmd))
	stats["payments"] = payments
	stats["paymentsTotal"] = cmds[9].(*redis.IntCmd).Val()

	totalHashrate, miners := convertMinersStats(window, cmds[1].(*redis.ZSliceCmd))
	stats["miners"] = miners
	stats["minersTotal"] = len(miners)
	stats["hashrate"] = totalHashrate
	return stats, nil
}

func (r *RedisClient) CollectWorkersStats(sWindow, lWindow time.Duration, login string) (map[string]interface{}, error) {
	smallWindow := int64(sWindow / time.Second)
	largeWindow := int64(lWindow / time.Second)
	stats := make(map[string]interface{})

	now := util.MakeTimestamp() / 1000

	cmds, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.ZRemRangeByScore(ctx, r.formatKey("hashrate", login), "-inf", fmt.Sprint("(", now-largeWindow))
		tx.ZRangeWithScores(ctx, r.formatKey("hashrate", login), 0, -1)
		return nil
	})

	if err != nil {
		return nil, err
	}

	totalHashrate := int64(0)
	currentHashrate := int64(0)
	online := int64(0)
	offline := int64(0)
	workers := convertWorkersStats(smallWindow, cmds[1].(*redis.ZSliceCmd))

	for id, worker := range workers {
		timeOnline := now - worker.startedAt
		if timeOnline < 600 {
			timeOnline = 600
		}

		boundary := timeOnline
		if timeOnline >= smallWindow {
			boundary = smallWindow
		}
		worker.HR = worker.HR / boundary

		boundary = timeOnline
		if timeOnline >= largeWindow {
			boundary = largeWindow
		}
		worker.TotalHR = worker.TotalHR / boundary

		if worker.LastBeat < (now - smallWindow/2) {
			worker.Offline = true
			offline++
		} else {
			online++
		}

		currentHashrate += worker.HR
		totalHashrate += worker.TotalHR
		workers[id] = worker
	}
	stats["workers"] = workers
	stats["workersTotal"] = len(workers)
	stats["workersOnline"] = online
	stats["workersOffline"] = offline
	stats["hashrate"] = totalHashrate
	stats["currentHashrate"] = currentHashrate
	return stats, nil
}

func (r *RedisClient) CollectLuckStats(windows []int) (map[string]interface{}, error) {
	stats := make(map[string]interface{})

	max := int64(windows[len(windows)-1])

	cmds, err := r.client.TxPipelined(ctx, func(tx redis.Pipeliner) error {
		tx.ZRevRangeWithScores(ctx, r.formatKey("blocks", "immature"), 0, -1)
		tx.ZRevRangeWithScores(ctx, r.formatKey("blocks", "matured"), 0, max-1)
		return nil
	})
	if err != nil {
		return stats, err
	}
	blocks := convertBlockResults(cmds[0].(*redis.ZSliceCmd), cmds[1].(*redis.ZSliceCmd))

	calcLuck := func(max int) (int, float64, float64, float64) {
		var total int
		var sharesDiff, uncles, orphans float64
		for i, block := range blocks {
			if i > (max - 1) {
				break
			}
			if block.Uncle {
				uncles++
			}
			if block.Orphan {
				orphans++
			}
			sharesDiff += float64(block.TotalShares) / float64(block.Difficulty)
			total++
		}
		if total > 0 {
			sharesDiff /= float64(total)
			uncles /= float64(total)
			orphans /= float64(total)
		}
		return total, sharesDiff, uncles, orphans
	}
	for _, max := range windows {
		total, sharesDiff, uncleRate, orphanRate := calcLuck(max)
		row := map[string]float64{
			"luck": sharesDiff, "uncleRate": uncleRate, "orphanRate": orphanRate,
		}
		stats[strconv.Itoa(total)] = row
		if total < max {
			break
		}
	}
	return stats, nil
}

func convertCandidateResults(raw *redis.ZSliceCmd) []*BlockData {
	var result []*BlockData
	for _, v := range raw.Val() {
		// "nonce:powHash:mixDigest:timestamp:diff:totalShares"
		block := BlockData{}
		block.Height = int64(v.Score)
		block.RoundHeight = block.Height
		fields := strings.Split(v.Member.(string), ":")
		block.Nonce = fields[0]
		block.PowHash = fields[1]
		block.MixDigest = fields[2]
		block.Timestamp, _ = strconv.ParseInt(fields[3], 10, 64)
		block.Difficulty, _ = strconv.ParseInt(fields[4], 10, 64)
		block.TotalShares, _ = strconv.ParseInt(fields[5], 10, 64)
		block.candidateKey = v.Member.(string)
		result = append(result, &block)
	}
	return result
}

func convertBlockResults(rows ...*redis.ZSliceCmd) []*BlockData {
	var result []*BlockData
	for _, row := range rows {
		for _, v := range row.Val() {
			// "uncleHeight:orphan:nonce:blockHash:timestamp:diff:totalShares:rewardInWei"
			block := BlockData{}
			block.Height = int64(v.Score)
			block.RoundHeight = block.Height
			fields := strings.Split(v.Member.(string), ":")
			block.UncleHeight, _ = strconv.ParseInt(fields[0], 10, 64)
			block.Uncle = block.UncleHeight > 0
			block.Orphan, _ = strconv.ParseBool(fields[1])
			block.Nonce = fields[2]
			block.Hash = fields[3]
			block.Timestamp, _ = strconv.ParseInt(fields[4], 10, 64)
			block.Difficulty, _ = strconv.ParseInt(fields[5], 10, 64)
			block.TotalShares, _ = strconv.ParseInt(fields[6], 10, 64)
			block.RewardString = fields[7]
			block.ImmatureReward = fields[7]
			block.immatureKey = v.Member.(string)
			result = append(result, &block)
		}
	}
	return result
}

// Build per login workers's total shares map {'rig-1': 12345, 'rig-2': 6789, ...}
// TS => diff, id, ms
func convertWorkersStats(window int64, raw *redis.ZSliceCmd) map[string]Worker {
	now := util.MakeTimestamp() / 1000
	workers := make(map[string]Worker)

	for _, v := range raw.Val() {
		parts := strings.Split(v.Member.(string), ":")
		share, _ := strconv.ParseInt(parts[0], 10, 64)
		id := parts[1]
		score := int64(v.Score)
		worker := workers[id]

		// Add for large window
		worker.TotalHR += share

		// Add for small window if matches
		if score >= now-window {
			worker.HR += share
		}

		if worker.LastBeat < score {
			worker.LastBeat = score
		}
		if worker.startedAt > score || worker.startedAt == 0 {
			worker.startedAt = score
		}
		workers[id] = worker
	}
	return workers
}

func convertMinersStats(window int64, raw *redis.ZSliceCmd) (int64, map[string]Miner) {
	now := util.MakeTimestamp() / 1000
	miners := make(map[string]Miner)
	totalHashrate := int64(0)

	for _, v := range raw.Val() {
		parts := strings.Split(v.Member.(string), ":")
		share, _ := strconv.ParseInt(parts[0], 10, 64)
		id := parts[1]
		score := int64(v.Score)
		miner := miners[id]
		miner.HR += share

		if miner.LastBeat < score {
			miner.LastBeat = score
		}
		if miner.startedAt > score || miner.startedAt == 0 {
			miner.startedAt = score
		}
		miners[id] = miner
	}

	for id, miner := range miners {
		timeOnline := now - miner.startedAt
		if timeOnline < 600 {
			timeOnline = 600
		}

		boundary := timeOnline
		if timeOnline >= window {
			boundary = window
		}
		miner.HR = miner.HR / boundary

		if miner.LastBeat < (now - window/2) {
			miner.Offline = true
		}
		totalHashrate += miner.HR
		miners[id] = miner
	}
	return totalHashrate, miners
}

func convertPaymentsResults(raw *redis.ZSliceCmd) []map[string]interface{} {
	var result []map[string]interface{}
	for _, v := range raw.Val() {
		tx := make(map[string]interface{})
		tx["timestamp"] = int64(v.Score)
		fields := strings.Split(v.Member.(string), ":")
		tx["tx"] = fields[0]
		// Individual or whole payments row
		if len(fields) < 3 {
			tx["amount"], _ = strconv.ParseInt(fields[1], 10, 64)
		} else {
			tx["address"] = fields[1]
			tx["amount"], _ = strconv.ParseInt(fields[2], 10, 64)
		}
		result = append(result, tx)
	}
	return result
}

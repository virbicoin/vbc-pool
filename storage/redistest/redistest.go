// Package redistest makes a go-redis client fail on purpose. The pool's tests use it to see what is
// left in Redis, and what the pool does next, when a write does not get there or gets there and its
// answer is lost.
package redistest

import (
	"context"
	"errors"
	"sync"

	"github.com/redis/go-redis/v9"
)

// The two kinds of request the pool writes with.
const (
	Script = "script" // EVALSHA, and the EVAL that follows it when Redis does not know the script yet
	Exec   = "exec"   // a MULTI/EXEC transaction
)

// ErrBroken is the error of a request that Faults made fail.
var ErrBroken = errors.New("the connection to Redis broke (made up by the test)")

// Faults is a hook for a go-redis client (AddHook). Of each kind of request, the next Pass go
// through, the next Refuse after them do not reach Redis, and the next Lose after those are carried
// out and their answer dropped: Redis has done the work, and the pool is told that it failed.
// Before, when set, is called once, right before the next transaction goes out. Every other request
// passes, and so do the pipelines a new connection sets itself up with.
type Faults struct {
	Pass   map[string]int
	Refuse map[string]int
	Lose   map[string]int
	Before func()

	mu   sync.Mutex
	sent map[string]int
}

// Sent tells how many requests of a kind the client has sent, the failed ones included.
func (f *Faults) Sent(kind string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[kind]
}

func (f *Faults) take(kind string, count bool) (refuse, lose bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if count {
		if f.sent == nil {
			f.sent = map[string]int{}
		}
		f.sent[kind]++
	}
	if f.Pass[kind] > 0 {
		// counted with the request itself, not with the EVAL that follows an unknown script
		if count {
			f.Pass[kind]--
		}
		return false, false
	}
	if f.Refuse[kind] > 0 {
		f.Refuse[kind]--
		return true, false
	}
	return false, f.Lose[kind] > 0
}

func (f *Faults) lost(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Lose[kind]--
}

func (f *Faults) DialHook(next redis.DialHook) redis.DialHook { return next }

func (f *Faults) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := cmd.Name()
		if name != "evalsha" && name != "eval" {
			return next(ctx, cmd)
		}
		refuse, lose := f.take(Script, name == "evalsha")
		if refuse {
			cmd.SetErr(ErrBroken)
			return ErrBroken
		}
		err := next(ctx, cmd)
		// Redis does not know the script yet: the client sends it whole next, and that one runs
		if !lose || redis.HasErrorPrefix(err, "NOSCRIPT") {
			return err
		}
		f.lost(Script)
		cmd.SetErr(ErrBroken)
		return ErrBroken
	}
}

func (f *Faults) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) < 2 || cmds[0].Name() != "multi" || cmds[len(cmds)-1].Name() != "exec" {
			return next(ctx, cmds)
		}
		f.mu.Lock()
		before := f.Before
		f.Before = nil
		f.mu.Unlock()
		if before != nil {
			before()
		}
		fail := func() error {
			for _, cmd := range cmds {
				cmd.SetErr(ErrBroken)
			}
			return ErrBroken
		}
		refuse, lose := f.take(Exec, true)
		if refuse {
			return fail()
		}
		err := next(ctx, cmds)
		if !lose {
			return err
		}
		f.lost(Exec)
		return fail()
	}
}

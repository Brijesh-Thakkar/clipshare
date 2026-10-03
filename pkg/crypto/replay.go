package crypto

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// ErrReplay means an authentic message was delivered more than once.
	ErrReplay = errors.New("replayed message rejected")
	// ErrStaleMessage means the (authenticated) timestamp is outside the
	// accepted window. Usually clock skew between machines, or a replay of
	// an old capture.
	ErrStaleMessage = errors.New("message timestamp outside accepted window (check clocks on both machines)")
	// ErrReplayCacheFull is returned instead of evicting: evicting an entry
	// that is still inside the window would re-open a replay hole.
	ErrReplayCacheFull = errors.New("replay cache full; rejecting message")
)

const (
	// DefaultMaxSkew is the accepted difference between sender timestamp and
	// receiver clock, in either direction.
	DefaultMaxSkew = 60 * time.Second
	// DefaultReplayCacheSize bounds receiver memory (~20 B key + overhead
	// per entry, i.e. well under 1 MiB).
	DefaultReplayCacheSize = 4096
)

type replayKey [nonceLen + len(SenderID{})]byte

type replayEntry struct {
	key     replayKey
	expires time.Time
}

// replayGuard remembers recently accepted messages. It only ever sees
// messages that already passed AEAD authentication, so an attacker without
// the password cannot fill it.
type replayGuard struct {
	mu   sync.Mutex
	skew time.Duration
	max  int
	seen map[replayKey]struct{}
	fifo []replayEntry // ordered by acceptance time
}

func newReplayGuard(skew time.Duration, max int) *replayGuard {
	return &replayGuard{skew: skew, max: max, seen: make(map[replayKey]struct{})}
}

// accept records the message or returns why it must be rejected.
//
// A message with timestamp ts is acceptable while |now-ts| <= skew, so it
// stays replayable until at most now+2*skew after first acceptance; entries
// are retained for exactly that long. After that the timestamp check alone
// rejects it.
func (g *replayGuard) accept(key replayKey, ts, now time.Time) error {
	if d := now.Sub(ts); d > g.skew || d < -g.skew {
		return fmt.Errorf("%w: sender clock differs from ours by %s", ErrStaleMessage, d.Round(time.Second))
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	// Purge expired entries from the head.
	i := 0
	for i < len(g.fifo) && !g.fifo[i].expires.After(now) {
		delete(g.seen, g.fifo[i].key)
		i++
	}
	g.fifo = g.fifo[i:]

	if _, dup := g.seen[key]; dup {
		return ErrReplay
	}
	if len(g.seen) >= g.max {
		return ErrReplayCacheFull
	}

	g.seen[key] = struct{}{}
	g.fifo = append(g.fifo, replayEntry{key: key, expires: now.Add(2 * g.skew)})
	return nil
}

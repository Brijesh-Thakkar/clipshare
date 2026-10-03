package sync

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// Debounced pull, receiver side.
//
// This is NOT lazy transfer. The receiver fetches after a short settle delay whether or not anyone
// pastes; what it saves is the transfers of items the user replaced within moments (copying several
// things in quick succession costs one transfer, for the last). Genuinely lazy transfer (the receiver
// owns the selection and fetches only when another application asks to paste) is the recorded eventual
// target; see docs/DECISIONS.md.

// ErrGone is returned by a fetch when the sender no longer has the announced item (it was superseded or
// expired). The Puller treats it as "superseded", not as a failure, and does not retry.
var ErrGone = errors.New("the sender no longer has the announced item")

// Announcement is a verified ref plus where to fetch from.
type Announcement struct {
	Ref  wire.Ref
	From [8]byte // the sender's label
	Addr string  // host:port of the sender's transport
}

// PullKind classifies a PullEvent.
type PullKind int

const (
	PullScheduled    PullKind = iota + 1 // an announcement will be fetched after the settle delay
	PullReplaced                         // an announcement replaced an earlier one that was never fetched
	PullSkippedOlder                     // the announced copy is not newer than what this node has: not fetched
	PullFetching                         // the settle delay elapsed; fetching
	PullApplied                          // fetched, verified and written to the clipboard
	PullSuperseded                       // a fetch finished (or was cancelled) but a newer copy/announcement won; data dropped
	PullGone                             // the sender no longer had the item
	PullFailed                           // the fetch failed twice (Err says why)
)

func (k PullKind) String() string {
	return [...]string{"?", "scheduled", "replaced", "skipped-older", "fetching", "applied", "superseded", "gone", "failed"}[k]
}

// PullEvent makes every outcome observable. It carries sizes and errors, never clipboard content.
type PullEvent struct {
	Kind PullKind
	Ann  Announcement
	Err  error
}

// PullConfig wires a Puller. All fields except RetryDelay and After are required.
type PullConfig struct {
	// Settle is how long an announcement waits for a newer one before it is fetched.
	Settle time.Duration

	// Fetch retrieves and verifies the announced item (ErrGone if the sender no longer has it).
	Fetch func(ctx context.Context, a Announcement) (clipboard.Item, error)

	// Newer reports whether a copy with this origin would currently be applied (Engine.Newer).
	Newer func(from [8]byte, meta Meta) bool

	// Apply writes the item to the clipboard (Engine.ApplyRemote).
	Apply func(ctx context.Context, item clipboard.Item, from [8]byte, meta Meta) (Result, error)

	OnEvent func(PullEvent)

	// RetryDelay is the pause before the single retry of a failed fetch (default 1 s).
	RetryDelay time.Duration

	// After schedules f after d and returns a stop function (time.AfterFunc in production).
	After func(d time.Duration, f func()) (stop func() bool)
}

// Puller holds at most one pending announcement (the latest) and at most one fetch in flight, so the
// number of concurrent fetches is bounded by construction.
type Puller struct {
	cfg PullConfig

	mu      sync.Mutex
	gen     uint64 // bumped by every announcement; a fetch for an older gen is superseded
	pending *Announcement
	stop    func() bool
	cancel  context.CancelFunc // cancels the fetch in flight, if any
	stopped bool
}

// NewPuller returns a Puller.
func NewPuller(cfg PullConfig) *Puller {
	if cfg.RetryDelay == 0 {
		cfg.RetryDelay = time.Second
	}
	if cfg.After == nil {
		cfg.After = func(d time.Duration, f func()) func() bool {
			t := time.AfterFunc(d, f)
			return t.Stop
		}
	}
	if cfg.OnEvent == nil {
		cfg.OnEvent = func(PullEvent) {}
	}
	return &Puller{cfg: cfg}
}

// OnAnnounce registers a verified announcement. It supersedes any pending one, restarts the settle
// delay and cancels a fetch still running for an older announcement.
func (p *Puller) OnAnnounce(ctx context.Context, a Announcement) {
	if !p.cfg.Newer(a.From, Meta{CopiedAt: a.Ref.Meta.CopiedAt, Seq: a.Ref.Meta.Seq}) {
		p.cfg.OnEvent(PullEvent{Kind: PullSkippedOlder, Ann: a})
		return
	}

	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return
	}

	replaced := p.pending != nil
	if p.stop != nil {
		p.stop()
	}
	if p.cancel != nil {
		p.cancel()
	}

	p.gen++
	gen := p.gen
	p.pending = &a
	p.stop = p.cfg.After(p.cfg.Settle, func() { p.run(ctx, gen) })
	p.mu.Unlock()

	if replaced {
		p.cfg.OnEvent(PullEvent{Kind: PullReplaced, Ann: a})
	}
	p.cfg.OnEvent(PullEvent{Kind: PullScheduled, Ann: a})
}

// Stop cancels the pending announcement and any fetch in flight.
func (p *Puller) Stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	p.pending = nil
	if p.stop != nil {
		p.stop()
	}
	if p.cancel != nil {
		p.cancel()
	}
}

func (p *Puller) run(parent context.Context, gen uint64) {
	p.mu.Lock()
	if p.stopped || gen != p.gen || p.pending == nil {
		p.mu.Unlock()
		return
	}
	a := *p.pending
	p.pending = nil
	ctx, cancel := context.WithCancel(parent)
	p.cancel = cancel
	p.mu.Unlock()
	defer cancel()

	emit := func(k PullKind, err error) { p.cfg.OnEvent(PullEvent{Kind: k, Ann: a, Err: err}) }
	meta := Meta{CopiedAt: a.Ref.Meta.CopiedAt, Seq: a.Ref.Meta.Seq}

	if !p.cfg.Newer(a.From, meta) {
		emit(PullSkippedOlder, nil)
		return
	}

	emit(PullFetching, nil)

	item, err := p.fetchWithRetry(ctx, a)

	if p.superseded(gen) || ctx.Err() != nil {
		emit(PullSuperseded, nil)
		return
	}

	switch {
	case errors.Is(err, ErrGone):
		emit(PullGone, nil)
		return
	case err != nil:
		emit(PullFailed, err)
		return
	}

	// The clipboard may have moved on while the bytes were in flight.
	if !p.cfg.Newer(a.From, meta) {
		emit(PullSuperseded, nil)
		return
	}

	if res, err := p.cfg.Apply(ctx, item, a.From, meta); err != nil {
		emit(PullFailed, err)
	} else if res == Superseded {
		emit(PullSuperseded, nil)
	} else {
		emit(PullApplied, nil)
	}
}

func (p *Puller) superseded(gen uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped || gen != p.gen
}

func (p *Puller) fetchWithRetry(ctx context.Context, a Announcement) (clipboard.Item, error) {
	item, err := p.cfg.Fetch(ctx, a)
	if err == nil || errors.Is(err, ErrGone) || ctx.Err() != nil {
		return item, err
	}

	select {
	case <-ctx.Done():
		return clipboard.Item{}, ctx.Err()
	case <-time.After(p.cfg.RetryDelay):
	}

	return p.cfg.Fetch(ctx, a)
}

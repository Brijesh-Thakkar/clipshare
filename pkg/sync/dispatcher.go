package sync

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// DefaultHoldTTL is how long an undelivered clipboard item is kept waiting for
// a peer. It covers what actually happens in practice: the daemon has just
// started (peers are announced every 3 s) or the network just came back, so a
// peer shows up within seconds. It is short on purpose: after that the item is
// stale, the user has moved on, and the daemon should not keep clipboard data
// in memory for something nobody asked it to remember.
const DefaultHoldTTL = 30 * time.Second

// MaxRejectedAttempts is how many times one copy is attempted when peers REFUSE it (a clock mismatch, a size limit...) before it
// is dropped with a single warning. A peer that has refused an item is unlikely to accept it on the fourth try, and warning again
// on every new peer appearance is noise rather than resilience. Unreachable peers are a different case and do not count: the
// copy waits for them, bounded by the hold TTL.
const MaxRejectedAttempts = 3

// SendResult is what one send attempt achieved.
type SendResult struct {
	Delivered int    // peers that accepted (or could not say, e.g. an older peer that does not acknowledge)
	Rejected  int    // peers that received the copy and refused it
	Reason    string // one refusal's reason, for the warning when the copy is finally dropped
}

// SendFunc delivers item to peers and reports what happened.
// It is responsible for encrypting at send time (so the message timestamp is
// fresh) and must respect ctx.
type SendFunc func(ctx context.Context, peers []string, item clipboard.Item, meta Meta) SendResult

// Dispatcher decides when a local clipboard item is sent.
//
// The Engine reports a local copy exactly once (it remembers the hash to stop
// loops). If that copy happens when no peer is known yet, "send to everyone
// currently known" is a send to nobody, and the item would be lost: the engine
// will never report it again. Dispatcher therefore keeps ONE undelivered item,
// the most recent, and delivers it as soon as a peer can be reached.
//
// Deliberately NOT a queue: only the latest copy is meaningful (it replaced the
// earlier ones in the user's clipboard), so a newer copy simply replaces the held
// one. The hold is bounded by ttl. Sending and holding are serialized by one
// lock, so a delayed flush of an older item can never land after a newer copy.
type Dispatcher struct {
	peers func() []string
	send  SendFunc
	ttl   time.Duration
	now   func() time.Time

	mu   sync.Mutex
	held *heldItem

	// lastHoldNotice is when the user was last told a copy is being held, so that a run of copies in one episode
	// (no peer found yet) produces one line rather than one per copy.
	lastHoldNotice time.Time

	wake chan struct{}
}

type heldItem struct {
	item clipboard.Item
	meta Meta      // when it was COPIED: a held item is sent later, but keeps its copy time
	at   time.Time // when it started being held (for the TTL)

	rejections int // how many send attempts peers refused (see MaxRejectedAttempts)
}

// NewDispatcher returns a Dispatcher. peers lists the currently known peer
// addresses; send performs the delivery; ttl bounds how long an undelivered
// item is kept (DefaultHoldTTL).
func NewDispatcher(peers func() []string, send SendFunc, ttl time.Duration) *Dispatcher {
	return &Dispatcher{
		peers: peers,
		send:  send,
		ttl:   ttl,
		now:   time.Now,
		wake:  make(chan struct{}, 1),
	}
}

// OnLocalChange handles a new local clipboard item: send it now if any peer is
// known, otherwise (or if nobody could be reached) hold it for later.
func (d *Dispatcher) OnLocalChange(ctx context.Context, item clipboard.Item, meta Meta) {
	d.mu.Lock()
	defer d.mu.Unlock()

	// A new copy supersedes whatever was being held.
	d.held = nil

	d.attempt(ctx, item, meta, d.now(), 0)
}

// attempt sends item or holds it. d.mu must be held.
func (d *Dispatcher) attempt(ctx context.Context, item clipboard.Item, meta Meta, heldAt time.Time, rejections int) {
	peers := d.peers()

	if len(peers) > 0 {
		res := d.send(ctx, peers, item, meta)
		if res.Delivered > 0 {
			return
		}

		if res.Rejected > 0 {
			rejections++
			if rejections >= MaxRejectedAttempts {
				slog.Warn("a copy was dropped: peers keep rejecting it",
					"bytes", len(item.Data), "attempts", rejections, "reason", res.Reason,
					"action", "fix the cause named in the reason; the next copy starts afresh")
				return
			}
		}
	}

	// Nobody to send to, or nobody reachable. Keep a private copy (the caller
	// may reuse its buffer) and wait for a peer to appear.
	d.held = &heldItem{
		item: clipboard.Item{Data: append([]byte(nil), item.Data...), Format: item.Format},
		meta: meta,
		at:   heldAt,

		rejections: rejections,
	}
	slog.Debug("holding clipboard item until a peer is reachable",
		"bytes", len(item.Data), "peers_known", len(peers), "ttl", d.ttl)

	// The user's only feedback channel is the log: say once per episode that the copy has not reached anyone yet.
	if now := d.now(); d.lastHoldNotice.IsZero() || now.Sub(d.lastHoldNotice) >= d.ttl {
		d.lastHoldNotice = now
		slog.Info("no peer is reachable yet; holding the copy and sending it when one appears",
			"peers_known", len(peers), "hold_for", d.ttl.String(),
			"hint", "start ClipShare with the same password on another machine on this network")
	}
}

// PeerAppeared tells the dispatcher that a new peer address is known. It never
// blocks (it is called from the discovery goroutine); Run does the sending.
func (d *Dispatcher) PeerAppeared() {
	select {
	case d.wake <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// Run delivers held items whenever PeerAppeared signals, until ctx is done.
func (d *Dispatcher) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			d.Flush(ctx)
		}
	}
}

// Flush tries to deliver the held item. It reports whether one was delivered.
// An item older than the TTL is dropped instead.
func (d *Dispatcher) Flush(ctx context.Context) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	h := d.held
	if h == nil {
		return false
	}

	if age := d.now().Sub(h.at); age > d.ttl {
		d.held = nil
		// The copy never reached anyone: this was a DEBUG line, invisible at the default level.
		slog.Warn("a copy was not delivered: no peer appeared in time",
			"bytes", len(h.item.Data), "waited", age.Round(time.Second).String(), "limit", d.ttl.String(),
			"check", "are the other machines running, on this network, with the same password and clocks within 60 s?")
		return false
	}

	peers := d.peers()
	if len(peers) == 0 {
		return false
	}

	res := d.send(ctx, peers, h.item, h.meta)
	if res.Delivered == 0 {
		if res.Rejected > 0 {
			h.rejections++
			if h.rejections >= MaxRejectedAttempts {
				d.held = nil
				slog.Warn("a copy was dropped: peers keep rejecting it",
					"bytes", len(h.item.Data), "attempts", h.rejections, "reason", res.Reason,
					"action", "fix the cause named in the reason; the next copy starts afresh")
			}
		}
		return false // keep holding (unless dropped above); the next new peer retries
	}

	d.held = nil
	slog.Debug("delivered held clipboard item", "bytes", len(h.item.Data), "peers", len(peers))
	return true
}

// hasHeld reports whether an item is currently held (tests).
func (d *Dispatcher) hasHeld() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.held != nil
}

package sync

import (
	"context"
	"errors"
	"fmt"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// harness drives a Puller with a manual timer and recorded events, so nothing depends on real time.
type harness struct {
	t *testing.T
	p *Puller

	mu     gosync.Mutex
	timers []*manualTimer
	events chan PullEvent

	fetches chan Announcement // every fetch call, in order
	// fetchFn decides the result of a fetch.
	fetchFn func(ctx context.Context, a Announcement) (clipboard.Item, error)

	applied chan clipboard.Item
	newer   atomic.Bool
}

type manualTimer struct {
	f       func()
	stopped bool
}

func newHarness(t *testing.T) *harness {
	h := &harness{
		t:       t,
		events:  make(chan PullEvent, 64),
		fetches: make(chan Announcement, 64),
		applied: make(chan clipboard.Item, 64),
	}
	h.newer.Store(true)
	h.fetchFn = func(context.Context, Announcement) (clipboard.Item, error) { return txt("content"), nil }
	h.p = NewPuller(PullConfig{
		Settle: 2 * time.Second,
		Fetch: func(ctx context.Context, a Announcement) (clipboard.Item, error) {
			h.fetches <- a
			return h.fetchFn(ctx, a)
		},
		Newer: func([8]byte, Meta) bool { return h.newer.Load() },
		Apply: func(_ context.Context, item clipboard.Item, _ [8]byte, _ Meta) (Result, error) {
			h.applied <- item
			return Applied, nil
		},
		OnEvent: func(e PullEvent) { h.events <- e },
		After: func(_ time.Duration, f func()) func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			mt := &manualTimer{f: f}
			h.timers = append(h.timers, mt)
			return func() bool {
				h.mu.Lock()
				defer h.mu.Unlock()
				was := !mt.stopped
				mt.stopped = true
				return was
			}
		},
		RetryDelay: time.Millisecond,
	})
	return h
}

// fire runs the newest armed, un-stopped timer (the settle timer) synchronously.
func (h *harness) fire() {
	h.mu.Lock()
	var f func()
	for i := len(h.timers) - 1; i >= 0; i-- {
		if !h.timers[i].stopped {
			h.timers[i].stopped = true
			f = h.timers[i].f
			break
		}
	}
	h.mu.Unlock()
	if f == nil {
		h.t.Fatal("no armed timer to fire")
	}
	go f() // a real timer callback runs on its own goroutine
}

func (h *harness) armed() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, t := range h.timers {
		if !t.stopped {
			n++
		}
	}
	return n
}

func (h *harness) event(want PullKind) PullEvent {
	h.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case e := <-h.events:
			if e.Kind == want {
				return e
			}
		case <-deadline:
			h.t.Fatalf("no %v event", want)
		}
	}
}

func ann(n byte) Announcement {
	return Announcement{Ref: wire.Ref{Token: wire.Token{n}, Size: 7, Format: clipboard.FormatText}, Addr: "10.0.0.1:1"}
}

func TestNothingIsFetchedBeforeTheSettleDelay(t *testing.T) {
	h := newHarness(t)
	h.p.OnAnnounce(context.Background(), ann(1))
	h.event(PullScheduled)

	if h.armed() != 1 {
		t.Fatalf("armed timers = %d", h.armed())
	}
	select {
	case <-h.fetches:
		t.Fatal("fetched before the settle delay elapsed")
	default: // the timer has not fired and fetches are only started by it: nothing can have raced
	}

	h.fire()
	h.event(PullApplied)
	if got := <-h.fetches; got.Ref.Token[0] != 1 {
		t.Fatalf("fetched %v", got.Ref.Token)
	}
	if got := <-h.applied; string(got.Data) != "content" {
		t.Fatalf("applied %q", got.Data)
	}
}

// The point of the design: a burst of copies costs ONE transfer, for the last one.
func TestOnlyTheLatestAnnouncementInABurstIsFetched(t *testing.T) {
	h := newHarness(t)
	for i := byte(1); i <= 5; i++ {
		h.p.OnAnnounce(context.Background(), ann(i))
	}
	h.event(PullReplaced)

	if h.armed() != 1 {
		t.Fatalf("armed timers = %d, want 1 (each announcement restarts the settle delay)", h.armed())
	}

	h.fire()
	h.event(PullApplied)

	if n := len(h.fetches); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
	if got := <-h.fetches; got.Ref.Token[0] != 5 {
		t.Fatalf("fetched announcement %d, want the latest (5)", got.Ref.Token[0])
	}
}

func TestAnnouncementThatWouldBeIgnoredIsNeverFetched(t *testing.T) {
	h := newHarness(t)
	h.newer.Store(false)
	h.p.OnAnnounce(context.Background(), ann(1))
	h.event(PullSkippedOlder)

	if h.armed() != 0 || len(h.fetches) != 0 {
		t.Fatalf("armed=%d fetches=%d for an announcement older than the clipboard", h.armed(), len(h.fetches))
	}
}

// An announcement that arrives while a fetch is running supersedes it: the running fetch is cancelled and
// its result, if it still arrives, is not applied.
func TestNewAnnouncementCancelsARunningFetchAndItsResultIsDropped(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	release := make(chan struct{})
	h.fetchFn = func(ctx context.Context, a Announcement) (clipboard.Item, error) {
		if a.Ref.Token[0] == 1 {
			close(started)
			<-release // a fetch that ignores cancellation and still returns data
			return txt("stale"), nil
		}
		return txt("fresh"), nil
	}

	h.p.OnAnnounce(context.Background(), ann(1))
	h.fire()
	<-started

	h.p.OnAnnounce(context.Background(), ann(2)) // supersedes while fetch 1 is in flight
	close(release)
	h.event(PullSuperseded)

	h.fire()
	h.event(PullApplied)

	if got := <-h.applied; string(got.Data) != "fresh" {
		t.Fatalf("applied %q; the superseded fetch's data must be dropped", got.Data)
	}
	if len(h.applied) != 0 {
		t.Fatal("more than one item applied")
	}
}

func TestGoneIsTreatedAsSupersededNotAsAFailure(t *testing.T) {
	h := newHarness(t)
	h.fetchFn = func(context.Context, Announcement) (clipboard.Item, error) { return clipboard.Item{}, ErrGone }
	h.p.OnAnnounce(context.Background(), ann(1))
	h.fire()
	h.event(PullGone)

	if len(h.fetches) != 1 {
		t.Fatalf("fetches = %d; a gone item must not be retried", len(h.fetches))
	}
	if len(h.applied) != 0 {
		t.Fatal("applied something")
	}
}

func TestAFailedFetchIsRetriedOnceThenReported(t *testing.T) {
	h := newHarness(t)
	boom := errors.New("peer vanished")
	h.fetchFn = func(context.Context, Announcement) (clipboard.Item, error) { return clipboard.Item{}, boom }
	h.p.OnAnnounce(context.Background(), ann(1))
	h.fire()

	e := h.event(PullFailed)
	if !errors.Is(e.Err, boom) {
		t.Fatalf("err = %v", e.Err)
	}
	if len(h.fetches) != 2 {
		t.Fatalf("fetches = %d, want exactly one retry", len(h.fetches))
	}
	if len(h.applied) != 0 {
		t.Fatal("applied after failure")
	}
}

func TestARetrySucceedsWhenThePeerComesBack(t *testing.T) {
	h := newHarness(t)
	var mu gosync.Mutex
	calls := 0
	h.fetchFn = func(context.Context, Announcement) (clipboard.Item, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return clipboard.Item{}, fmt.Errorf("connection reset")
		}
		return txt("second try"), nil
	}
	h.p.OnAnnounce(context.Background(), ann(1))
	h.fire()
	h.event(PullApplied)

	if got := <-h.applied; string(got.Data) != "second try" {
		t.Fatalf("applied %q", got.Data)
	}
}

// If the clipboard moved on while the fetch was running (a newer copy was applied or made locally), the
// fetched item is not written over it.
func TestFetchedItemIsNotAppliedOverANewerCopy(t *testing.T) {
	h := newHarness(t)
	h.fetchFn = func(context.Context, Announcement) (clipboard.Item, error) {
		h.newer.Store(false) // the node got a newer copy meanwhile
		return txt("late"), nil
	}
	h.p.OnAnnounce(context.Background(), ann(1))
	h.fire()
	h.event(PullSuperseded)

	if len(h.applied) != 0 {
		t.Fatal("a fetched item overwrote a newer copy")
	}
}

func TestStopCancelsEverything(t *testing.T) {
	h := newHarness(t)
	h.p.OnAnnounce(context.Background(), ann(1))
	h.p.Stop()
	if h.armed() != 0 {
		t.Fatal("settle timer still armed after Stop")
	}
}

// A fetch for an announcement that has been replaced is cancelled, not left to finish: the transfer it
// was making is exactly the waste debounced pull exists to avoid.
func TestReplacedFetchIsCancelled(t *testing.T) {
	h := newHarness(t)
	started := make(chan struct{})
	cancelled := make(chan struct{})
	h.fetchFn = func(ctx context.Context, a Announcement) (clipboard.Item, error) {
		if a.Ref.Token[0] == 1 {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return clipboard.Item{}, ctx.Err()
		}
		return txt("fresh"), nil
	}

	h.p.OnAnnounce(context.Background(), ann(1))
	h.fire()
	<-started
	h.p.OnAnnounce(context.Background(), ann(2))

	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the in-flight fetch was not cancelled by a newer announcement")
	}
}

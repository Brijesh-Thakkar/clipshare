package sync

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// notifyClipboard is a fakeClipboard that also reports changes, like the X11 backend with XFixes.
type notifyClipboard struct {
	*fakeClipboard
	events chan clipboard.Change // UNBUFFERED: a completed send means the engine took the event
	err    error                 // returned by Changes
}

func newNotifyClipboard() *notifyClipboard {
	return &notifyClipboard{fakeClipboard: &fakeClipboard{}, events: make(chan clipboard.Change)}
}

func (n *notifyClipboard) Changes(context.Context) (<-chan clipboard.Change, error) {
	if n.err != nil {
		return nil, n.err
	}
	return n.events, nil
}

// fire reports a change to the engine; because the channel is unbuffered, fire returns once the
// engine has received it, and the engine receives its next event only after fully handling this one.
func (n *notifyClipboard) fire(t *testing.T, token string) {
	t.Helper()
	select {
	case n.events <- clipboard.Change{Token: token}:
	case <-time.After(10 * time.Second):
		t.Fatal("the engine is not consuming change events")
	}
}

// testClock is the engine's injectable clock.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time          { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) Advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func eventEngine(board clipboard.Clipboard) (*Engine, *testClock) {
	clk := &testClock{t: time.Unix(1_800_000_000, 0)}
	e := NewEngine(board, time.Hour)
	e.now = clk.Now
	return e, clk
}

func text(s string) clipboard.Item {
	return clipboard.Item{Data: []byte(s), Format: clipboard.FormatText}
}

func start(t *testing.T, e *Engine) (received <-chan clipboard.Item, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	rec := make(chan clipboard.Item, 32)
	done := make(chan error, 1)
	go func() { done <- e.StartWatcher(ctx, func(it clipboard.Item, _ Meta) { rec <- it }) }()

	return rec, func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("StartWatcher: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("StartWatcher did not stop")
		}
	}
}

// What the clipboard held when the daemon started is not a copy: event mode reports nothing for it, and still reports the next copy
// even when it is identical to it (the user copied the same text again).
func TestEventModeDoesNotReportWhatTheClipboardHeldAtStartup(t *testing.T) {
	board := newNotifyClipboard()
	_ = board.Write(context.Background(), text("copied this morning"))
	e, clk := eventEngine(board)
	rec, stop := start(t, e)
	defer stop()
	awaitStarted(t, e)

	clk.Advance(3 * time.Second)
	board.fire(t, "re-copy") // accepted only after the watcher finished starting; handled before the next event is accepted
	got := mustReceive(t, rec, "the same text copied again after startup")
	if string(got.Data) != "copied this morning" {
		t.Fatalf("got %q", got.Data)
	}
	select {
	case extra := <-rec:
		t.Fatalf("a second report: %q (the startup content was reported too)", extra.Data)
	default:
	}
}

// THE PAPERCUT. Copying identical content a second time is a new copy in event mode.
func TestEventModeSendsAnIdenticalReCopy(t *testing.T) {
	board := newNotifyClipboard()
	e, clk := eventEngine(board)
	rec, stop := start(t, e)
	defer stop()
	awaitStarted(t, e)

	_ = board.Write(context.Background(), text("same text"))
	board.fire(t, "copy-1")
	if got := mustReceive(t, rec, "first copy"); string(got.Data) != "same text" {
		t.Fatalf("got %q", got.Data)
	}

	// The user copies the SAME text again, a few seconds later.
	clk.Advance(3 * time.Second)
	board.fire(t, "copy-2")
	if got := mustReceive(t, rec, "identical re-copy"); string(got.Data) != "same text" {
		t.Fatalf("got %q", got.Data)
	}

	// And again.
	clk.Advance(3 * time.Second)
	board.fire(t, "copy-3")
	mustReceive(t, rec, "second identical re-copy")
}

// The same copy reported twice in an instant (apps that assert ownership twice) is ONE copy.
func TestEventModeCollapsesImmediateRepeats(t *testing.T) {
	board := newNotifyClipboard()
	e, clk := eventEngine(board)
	rec, stop := start(t, e)
	defer stop()

	_ = board.Write(context.Background(), text("one copy"))
	board.fire(t, "a")
	mustReceive(t, rec, "the copy")

	clk.Advance(100 * time.Millisecond) // well inside repeatWindow
	board.fire(t, "b")                  // the duplicate event

	// Prove it was processed and suppressed: the NEXT delivery must be the following distinct copy,
	// not a second "one copy".
	clk.Advance(5 * time.Second)
	_ = board.Write(context.Background(), text("a different copy"))
	board.fire(t, "c")
	if got := mustReceive(t, rec, "the following copy"); string(got.Data) != "a different copy" {
		t.Fatalf("a duplicate event produced a second delivery (next delivery was %q)", got.Data)
	}
}

// Applying a peer's item must not be echoed straight back (ping-pong between two nodes), even if the
// backend's own-write filter misses and reports the change.
func TestEventModeSuppressesTheEchoOfARemoteItem(t *testing.T) {
	board := newNotifyClipboard()
	e, clk := eventEngine(board)
	rec, stop := start(t, e)
	defer stop()

	if err := e.OnRemoteItem(context.Background(), text("from a peer")); err != nil {
		t.Fatal(err)
	}
	clk.Advance(200 * time.Millisecond)
	board.fire(t, "echo of our own write")

	// Barrier: the next delivery must be the user's own copy, not the echo.
	clk.Advance(time.Second)
	_ = board.Write(context.Background(), text("user copy"))
	board.fire(t, "user")
	if got := mustReceive(t, rec, "user copy"); string(got.Data) != "user copy" {
		t.Fatalf("the remote item was echoed back (got %q)", got.Data)
	}
}

// ...but the suppression is short: the user copying that same text LATER is a real copy.
func TestEventModeSendsTheSameTextAfterTheEchoWindow(t *testing.T) {
	board := newNotifyClipboard()
	e, clk := eventEngine(board)
	rec, stop := start(t, e)
	defer stop()

	_ = e.OnRemoteItem(context.Background(), text("shared text"))

	clk.Advance(echoWindow + time.Second)
	board.fire(t, "user copies the same text")
	if got := mustReceive(t, rec, "the user's copy of identical text"); string(got.Data) != "shared text" {
		t.Fatalf("got %q", got.Data)
	}
}

func TestEventModeDoesNotPoll(t *testing.T) {
	board := newNotifyClipboard()
	e, _ := eventEngine(board)

	ticks := newManualTicker()
	e.newTicker = ticks.factory
	rec, stop := start(t, e)
	defer stop()

	_ = board.Write(context.Background(), text("event driven"))
	board.fire(t, "x")
	mustReceive(t, rec, "event-driven delivery")

	// The poll ticker was never consumed: the watcher is not polling.
	select {
	case ticks.ch <- time.Time{}:
		t.Fatal("the engine consumed a poll tick while event mode was active")
	default:
	}
}

func TestEventModeCarriesAnyFormat(t *testing.T) {
	board := newNotifyClipboard()
	e, _ := eventEngine(board)
	rec, stop := start(t, e)
	defer stop()

	png := clipboard.Item{Data: []byte("\x89PNG-bytes"), Format: clipboard.FormatPNG}
	_ = board.Write(context.Background(), png)
	board.fire(t, "img")
	got := mustReceive(t, rec, "png")
	if got.Format != clipboard.FormatPNG || !bytes.Equal(got.Data, png.Data) {
		t.Fatalf("got %+v", got)
	}
}

// If the event stream ends, the engine polls instead of going deaf.
func TestFallsBackToPollingWhenTheEventStreamCloses(t *testing.T) {
	board := newNotifyClipboard()
	e, _ := eventEngine(board)
	ticks := newManualTicker()
	e.newTicker = ticks.factory
	rec, stop := start(t, e)
	defer stop()

	close(board.events) // the X server went away

	awaitStarted(t, e)
	_ = board.Write(context.Background(), text("seen by polling"))
	ticks.tick(t) // returns only once the (now polling) watcher took the tick
	if got := mustReceive(t, rec, "polled delivery"); string(got.Data) != "seen by polling" {
		t.Fatalf("got %q", got.Data)
	}
}

func TestPollsWhenEventsCannotBeStarted(t *testing.T) {
	board := newNotifyClipboard()
	board.err = errors.New("no XFixes")
	e, _ := eventEngine(board)
	ticks := newManualTicker()
	e.newTicker = ticks.factory
	rec, stop := start(t, e)
	defer stop()

	awaitStarted(t, e)
	_ = board.Write(context.Background(), text("polled"))
	ticks.tick(t)
	mustReceive(t, rec, "polled delivery")
}

func TestEventsCanBeDisabled(t *testing.T) {
	board := newNotifyClipboard()
	e, _ := eventEngine(board)
	e.SetEvents(false)
	ticks := newManualTicker()
	e.newTicker = ticks.factory
	rec, stop := start(t, e)
	defer stop()

	awaitStarted(t, e)
	_ = board.Write(context.Background(), text("polling by choice"))
	ticks.tick(t)
	mustReceive(t, rec, "polled delivery")
}

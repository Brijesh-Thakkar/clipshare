package sync

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// errBoard offers a text format and fails every read (or every Formats call) with a configurable error.
type errBoard struct {
	formatsErr error
	readErr    error
	ok         atomic.Bool // when true, reads succeed with "fine"
}

func (b *errBoard) Formats(context.Context) ([]clipboard.Format, error) {
	if b.formatsErr != nil {
		return nil, b.formatsErr
	}
	return []clipboard.Format{clipboard.FormatText}, nil
}

func (b *errBoard) Read(context.Context, clipboard.Format) (clipboard.Item, error) {
	if b.ok.Load() {
		return txt("fine"), nil
	}
	return clipboard.Item{}, b.readErr
}

func (b *errBoard) Write(context.Context, clipboard.Item) error { return nil }

type skips struct{ ch chan Skip }

func newSkips() *skips { return &skips{ch: make(chan Skip, 32)} }

func (s *skips) record(k Skip) { s.ch <- k }

func (s *skips) next(t *testing.T) Skip {
	t.Helper()
	select {
	case k := <-s.ch:
		return k
	case <-time.After(10 * time.Second):
		t.Fatal("no skip was reported")
		return Skip{}
	}
}

func skipEngine(t *testing.T, board clipboard.Clipboard) (*Engine, *manualTicker, *skips, context.CancelFunc) {
	t.Helper()
	e := NewEngine(board, time.Millisecond)
	e.SetEvents(false)
	sk := newSkips()
	e.SetOnSkip(sk.record)
	ctx, cancel := context.WithCancel(context.Background())
	tk := newManualTicker()
	e.newTicker = tk.factory
	go func() { _ = e.StartWatcher(ctx, func(clipboard.Item, Meta) {}) }()
	return e, tk, sk, cancel
}

// A copy the daemon cannot sync must never vanish without a trace: this daemon has no UI, so a log line is the only
// way the user learns that their copy was not shared. The engine reports it (the daemon logs it).
func TestACopyThatIsTooLargeIsReported(t *testing.T) {
	board := &errBoard{readErr: fmt.Errorf("%w: more than 100 bytes", clipboard.ErrTooLarge)}
	_, tk, sk, cancel := skipEngine(t, board)
	defer cancel()

	tk.tick(t)
	got := sk.next(t)
	if got.Reason != SkipTooLarge || got.Detail == "" {
		t.Fatalf("skip = %+v", got)
	}
}

// An item offered only in formats we do not carry (BMP, JPEG, a file list) is reported with what WAS offered.
func TestACopyOfOnlyUnsupportedFormatsIsReportedWithTheOfferedFormats(t *testing.T) {
	board := &errBoard{formatsErr: &clipboard.NoSupportedFormatError{Offered: []string{"image/bmp", "image/jpeg"}}}
	_, tk, sk, cancel := skipEngine(t, board)
	defer cancel()

	tk.tick(t)
	got := sk.next(t)
	if got.Reason != SkipUnsupportedFormat || got.Detail != "image/bmp, image/jpeg" {
		t.Fatalf("skip = %+v", got)
	}
}

func TestAClipboardThatCannotBeReadIsReported(t *testing.T) {
	board := &errBoard{readErr: errors.Join(clipboard.ErrUnavailable, errors.New("xclip did not finish within 20s (selection owner stalled?)"))}
	_, tk, sk, cancel := skipEngine(t, board)
	defer cancel()

	tk.tick(t)
	got := sk.next(t)
	if got.Reason != SkipReadFailed || got.Detail == "" {
		t.Fatalf("skip = %+v", got)
	}
}

// Polling sees the same unsyncable item on every tick: it is reported once, not every 500 ms; a different problem, or
// a successful read in between, is reported again.
func TestPollingReportsTheSameSkipOnce(t *testing.T) {
	board := &errBoard{readErr: fmt.Errorf("%w: more than 100 bytes", clipboard.ErrTooLarge)}
	_, tk, sk, cancel := skipEngine(t, board)
	defer cancel()

	for i := 0; i < 5; i++ {
		tk.tick(t)
	}
	tk.tick(t) // barrier: every earlier tick has been fully processed
	sk.next(t)
	if n := len(sk.ch); n != 0 {
		t.Fatalf("the same skip was reported %d more times", n)
	}

	board.ok.Store(true)
	tk.tick(t) // a successful read resets the memory ...
	tk.tick(t) // ... barrier: a tick is accepted only after the previous one was fully processed, so the board must not change before this returns
	board.ok.Store(false)
	tk.tick(t)
	sk.next(t)
}

// Things that are normal are not reported: an empty clipboard, and a read cut short by shutdown.
func TestEmptyClipboardAndShutdownAreNotReported(t *testing.T) {
	board := &errBoard{formatsErr: clipboard.ErrEmpty}
	_, tk, sk, cancel := skipEngine(t, board)

	tk.tick(t)
	tk.tick(t)
	cancel()
	if n := len(sk.ch); n != 0 {
		t.Fatalf("%d skips reported for an empty clipboard", n)
	}
}

// Event mode: each event is a user action, so each unsyncable copy is reported (identical re-copies too).
func TestEventModeReportsEveryUnsyncableCopy(t *testing.T) {
	nb := &notifyClipboard{fakeClipboard: &fakeClipboard{}, events: make(chan clipboard.Change)}
	eb := &eventErrBoard{notifyClipboard: nb, err: fmt.Errorf("%w: more than 100 bytes", clipboard.ErrTooLarge)}
	e, _ := eventEngine(eb)
	e.SetEvents(true)
	sk := newSkips()
	e.SetOnSkip(sk.record)
	_, stop := start(t, e)
	defer stop()

	nb.fire(t, "1")
	sk.next(t)
	nb.fire(t, "2")
	sk.next(t)
}

type eventErrBoard struct {
	*notifyClipboard
	err error
}

func (b *eventErrBoard) Formats(context.Context) ([]clipboard.Format, error) {
	return []clipboard.Format{clipboard.FormatText}, nil
}

func (b *eventErrBoard) Read(context.Context, clipboard.Format) (clipboard.Item, error) {
	return clipboard.Item{}, b.err
}

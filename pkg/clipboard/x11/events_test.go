package x11

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// recorder collects every change in order, from a goroutine that reads promptly, so ordering
// assertions are about what was DELIVERED, not about timing.
type recorder struct {
	mu      sync.Mutex
	changes []clipboard.Change
	done    chan struct{}
}

func record(ch <-chan clipboard.Change) *recorder {
	r := &recorder{done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for c := range ch {
			r.mu.Lock()
			r.changes = append(r.changes, c)
			r.mu.Unlock()
		}
	}()
	return r
}

func (r *recorder) snapshot() []clipboard.Change {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]clipboard.Change(nil), r.changes...)
}

// waitCount waits (watchdog 10 s) until at least n changes have been recorded.
func (r *recorder) waitCount(t *testing.T, n int) []clipboard.Change {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if got := r.snapshot(); len(got) >= n {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d clipboard change(s); have %v", n, r.snapshot())
	return nil
}

// owner asks the X server which window currently owns the CLIPBOARD selection.
func owner(t *testing.T, display string) uint32 {
	t.Helper()
	conn, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	atom, err := xproto.InternAtom(conn, false, uint16(len("CLIPBOARD")), "CLIPBOARD").Reply()
	if err != nil {
		t.Fatal(err)
	}
	rep, err := xproto.GetSelectionOwner(conn, atom.Atom).Reply()
	if err != nil {
		t.Fatal(err)
	}
	return uint32(rep.Owner)
}

func ownerOf(c clipboard.Change) string { return strings.SplitN(c.Token, ":", 2)[0] }

func TestChangesReportsEveryForeignCopyEvenIdenticalOnes(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Changes(ctx)
	if err != nil {
		t.Fatalf("Changes: %v", err)
	}
	rec := record(ch)

	setRaw(t, display, "UTF8_STRING", []byte("same text"))
	first := rec.waitCount(t, 1)

	// THE PAPERCUT: copying the very same text again. Polling cannot see this; a selection event can.
	setRaw(t, display, "UTF8_STRING", []byte("same text"))
	both := rec.waitCount(t, 2)

	if both[0].Token == both[1].Token {
		t.Fatalf("an identical re-copy produced the same token %q: it would be deduplicated", both[0].Token)
	}
	_ = first
}

func TestOwnWritesAreNotReportedAsCopies(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := c.Changes(cctx)
	if err != nil {
		t.Fatal(err)
	}
	rec := record(ch)

	// 1. Our own write. It causes a selection-owner event that must NOT be reported.
	if err := c.Write(ctx, clipboard.Item{Data: []byte("written by clipshare"), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}

	// xclip returns before it has claimed the selection, so wait until our write really is the owner and learn its window.
	// (Asking who owns the selection after the foreign copy instead returns OUR window whenever the foreign xclip is slow.)
	var mine uint32
	for deadline := time.Now().Add(5 * time.Second); mine == 0; {
		if mine = owner(t, display); mine == 0 {
			if time.Now().After(deadline) {
				t.Fatal("our write never became the selection owner")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// 2. Now a foreign copy. Events arrive in order on one connection, so if our own write leaked,
	//    it is recorded BEFORE this one: the first recorded event must come from a different window than ours.
	setRaw(t, display, "UTF8_STRING", []byte("copied by another application"))

	got := rec.waitCount(t, 1)
	if ownerOf(got[0]) == fmt.Sprint(mine) {
		t.Fatalf("events = %v, the first is from our own write's window %d: our own write was reported", got, mine)
	}
	// And it is the foreign copy that is reported, exactly once: the selection ends up owned by the window the event names.
	for deadline := time.Now().Add(5 * time.Second); fmt.Sprint(owner(t, display)) != ownerOf(got[0]); {
		if time.Now().After(deadline) {
			t.Fatalf("event %v does not name the final owner of the selection", got[0])
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(rec.snapshot()); n != 1 {
		t.Fatalf("%d events, want exactly one: %v", n, rec.snapshot())
	}
}

// The window is for ONE write: a second, later foreign copy must be reported.
func TestOwnWriteFilteringDoesNotSwallowLaterCopies(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	cctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, _ := c.Changes(cctx)
	rec := record(ch)

	if err := c.Write(ctx, clipboard.Item{Data: []byte("mine"), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}
	setRaw(t, display, "UTF8_STRING", []byte("theirs 1"))
	rec.waitCount(t, 1)
	setRaw(t, display, "UTF8_STRING", []byte("theirs 2"))
	rec.waitCount(t, 2)
}

func TestChangesStopsAndClosesWhenTheContextIsDone(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}

	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	ch, err := c.Changes(ctx)
	if err != nil {
		t.Fatal(err)
	}

	cancel()

	select {
	case _, open := <-ch:
		if open {
			t.Fatal("received a change after cancel")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the channel was not closed after the context was cancelled")
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("goroutines leaked: %d before, %d after", before, after)
	}
}

func TestChangesFailsCleanlyWithoutAServer(t *testing.T) {
	c := &Clipboard{Display: ":59999"}
	ch, err := c.Changes(context.Background())
	if err == nil || ch != nil {
		t.Fatalf("expected an error and no channel, got %v, %v", ch, err)
	}
	if !errors.Is(err, clipboard.ErrUnavailable) {
		t.Fatalf("error should be ErrUnavailable so the caller falls back to polling: %v", err)
	}
}

// If the X server goes away mid-subscription the channel closes (the caller then polls).
func TestChangesChannelClosesWhenTheServerGoesAway(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}

	ch, err := c.Changes(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	killDisplay(t, display)

	select {
	case _, open := <-ch:
		for open {
			_, open = <-ch
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the channel stayed open after the X server died")
	}
}

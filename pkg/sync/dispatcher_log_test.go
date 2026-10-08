package sync

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer lets the slog handler and the test read and write one buffer safely.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// captureLogs routes the default slog logger to a buffer at DEBUG for the duration of the test.
func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// A copy made while no peer is known is HELD; the user has no other way to learn that it has not reached anyone yet. One
// INFO line per episode (not one per copy).
func TestAHeldCopyIsAnnouncedOncePerEpisode(t *testing.T) {
	logs := captureLogs(t)
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)

	d.OnLocalChange(context.Background(), txt("one"), Meta{})
	c.advance(time.Second)
	d.OnLocalChange(context.Background(), txt("two"), Meta{})

	if n := strings.Count(logs.String(), "level=INFO msg=\"no peer is reachable yet"); n != 1 {
		t.Fatalf("%d INFO lines for one episode (want 1):\n%s", n, logs.String())
	}

	// A new episode, long after the first, is announced again.
	c.advance(2 * time.Minute)
	d.OnLocalChange(context.Background(), txt("three"), Meta{})
	if n := strings.Count(logs.String(), "no peer is reachable yet"); n != 2 {
		t.Fatalf("a later episode was not announced (%d lines):\n%s", n, logs.String())
	}
}

// The held copy expiring means the user's copy NEVER reached anyone. That was a DEBUG line (invisible at the default
// level); it is a WARN.
func TestAHeldCopyThatExpiresIsAWarning(t *testing.T) {
	logs := captureLogs(t)
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)

	d.OnLocalChange(context.Background(), txt("never delivered"), Meta{})
	c.advance(31 * time.Second)
	f.setPeers("10.0.0.1:1")
	d.Flush(context.Background())

	got := logs.String()
	if !strings.Contains(got, "level=WARN") || !strings.Contains(got, "a copy was not delivered") {
		t.Fatalf("no warning when a held copy expired:\n%s", got)
	}
	if strings.Contains(got, "never delivered") {
		t.Fatal("clipboard content appeared in the log")
	}
}

// A peer that REFUSES a copy (clock mismatch, size limit ...) will not accept it on the fourth try either, and warning again on
// every new peer appearance is noise, not resilience. A rejected copy is retried, but at most MaxRejectedAttempts times in all; then
// it is dropped with ONE warning that carries the peer's reason.
func TestARejectedCopyIsAttemptedAtMostThreeTimesThenDroppedWithOneWarning(t *testing.T) {
	logs := captureLogs(t)
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	f.setPeers("10.0.0.1:1")
	f.setRejecting(1, "message timestamp outside accepted window (check clocks on both machines)")
	ctx := context.Background()

	if MaxRejectedAttempts != 3 {
		t.Fatalf("MaxRejectedAttempts = %d; the owner decided on 3", MaxRejectedAttempts)
	}

	d.OnLocalChange(ctx, txt("refused"), Meta{}) // attempt 1
	if !d.hasHeld() {
		t.Fatal("a rejected copy must be held for a retry")
	}
	d.Flush(ctx) // attempt 2
	d.Flush(ctx) // attempt 3: the last
	if n := len(f.payloads()); n != 3 {
		t.Fatalf("%d attempts, want exactly %d", n, MaxRejectedAttempts)
	}
	if d.hasHeld() {
		t.Fatal("the copy is still held after the last attempt")
	}

	d.Flush(ctx)
	d.PeerAppeared()
	d.Flush(ctx)
	if n := len(f.payloads()); n != 3 {
		t.Fatalf("a fourth attempt was made (%d sends)", n)
	}

	got := logs.String()
	if n := strings.Count(got, "level=WARN msg=\"a copy was dropped"); n != 1 {
		t.Fatalf("%d drop warnings, want exactly 1:\n%s", n, got)
	}
	for _, want := range []string{"check clocks", "attempts=3"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the warning lacks %q:\n%s", want, got)
		}
	}
}

// Only REFUSALS count. A peer that cannot be reached is not an attempt; the copy waits (bounded by the hold TTL) as before.
func TestUnreachablePeersDoNotCountAsRejections(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	f.setPeers("10.0.0.1:1")
	f.setDelivered(0) // nobody reached, nobody refused
	ctx := context.Background()

	d.OnLocalChange(ctx, txt("waiting"), Meta{})
	for i := 0; i < 10; i++ {
		d.Flush(ctx)
	}
	if !d.hasHeld() {
		t.Fatal("an unreachable peer made the dispatcher give up on the copy")
	}

	// Ten unreachable attempts count for nothing: two REFUSALS afterwards are attempts 1 and 2, not 11 and 12, and the copy is
	// still held (the third refusal would drop it).
	f.setRejecting(1, "no")
	d.Flush(ctx)
	d.Flush(ctx)
	if !d.hasHeld() {
		t.Fatal("unreachable attempts were counted towards the rejection cap")
	}
}

// The refusals are per item: a rejected copy that is then accepted is delivered, and a newer copy starts with a clean count.
func TestRejectionsAreCountedPerItem(t *testing.T) {
	f, c := &fakeNet{}, &clock{t: time.Unix(1e9, 0)}
	d := newTestDispatcher(f, c)
	f.setPeers("10.0.0.1:1")
	ctx := context.Background()

	f.setRejecting(1, "no")
	d.OnLocalChange(ctx, txt("first"), Meta{})
	d.Flush(ctx) // two rejections of "first"

	d.OnLocalChange(ctx, txt("second"), Meta{}) // a new item: its own count, attempt 1
	d.Flush(ctx)                                // attempt 2 of "second"
	f.setDelivered(-1)
	if !d.Flush(ctx) { // attempt 3: accepted
		t.Fatal("the second copy was not delivered although it had only been refused twice")
	}
}

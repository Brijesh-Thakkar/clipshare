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

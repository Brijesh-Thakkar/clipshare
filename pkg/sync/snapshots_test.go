package sync

import (
	"bytes"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

func TestSnapshotServesTheItemItAnnounced(t *testing.T) {
	s := NewSnapshots(time.Minute)
	item := txt("announced")
	tok := s.Put(item)

	// The store keeps its own copy: the caller reusing its buffer must not change what is served.
	item.Data[0] = 'X'

	got, ok := s.Get(tok)
	if !ok || !bytes.Equal(got.Data, []byte("announced")) || got.Format != clipboard.FormatText {
		t.Fatalf("Get = %q %v", got.Data, ok)
	}
}

// Only the latest announced item is meaningful: a newer one frees the older immediately, so a receiver
// that asks late for the older gets "gone", which it treats as superseded.
func TestNewSnapshotSupersedesAndFreesTheOld(t *testing.T) {
	s := NewSnapshots(time.Minute)
	old := s.Put(txt("old"))
	cur := s.Put(txt("new"))

	if _, ok := s.Get(old); ok {
		t.Fatal("a superseded snapshot is still served")
	}
	if got, ok := s.Get(cur); !ok || string(got.Data) != "new" {
		t.Fatalf("latest not served: %q %v", got.Data, ok)
	}
	if s.Held() != 1 {
		t.Fatalf("held = %d", s.Held())
	}
}

func TestSnapshotExpires(t *testing.T) {
	now := time.Unix(1_000, 0)
	s := NewSnapshots(time.Minute)
	s.now = func() time.Time { return now }
	tok := s.Put(txt("x"))

	now = now.Add(59 * time.Second)
	if _, ok := s.Get(tok); !ok {
		t.Fatal("expired too early")
	}
	now = now.Add(2 * time.Second)
	if _, ok := s.Get(tok); ok {
		t.Fatal("served after its TTL")
	}
	if s.Held() != 0 {
		t.Fatal("expired snapshot still held")
	}
}

// The memory is released by a timer too, not only when somebody next asks.
func TestSnapshotMemoryIsReleasedWithoutAnyRequest(t *testing.T) {
	s := NewSnapshots(10 * time.Millisecond)
	s.Put(txt("x"))

	deadline := time.Now().Add(5 * time.Second)
	for s.Held() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the snapshot was never released")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestUnknownTokenIsNotServed(t *testing.T) {
	s := NewSnapshots(time.Minute)
	s.Put(txt("x"))
	if _, ok := s.Get([16]byte{1}); ok {
		t.Fatal("served a token that was never issued")
	}
}

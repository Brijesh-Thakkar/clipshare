package discovery

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestOnNewPeerFiresForNewAddressesOnly(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	var calls atomic.Int32
	var last atomic.Value
	r.SetOnNewPeer(func(p Peer) { calls.Add(1); last.Store(p) })

	peerAt(r, "a", ":9090", "192.168.1.7")
	if calls.Load() != 1 {
		t.Fatalf("calls = %d after first beacon, want 1", calls.Load())
	}
	if p := last.Load().(Peer); p.Addr != "192.168.1.7:9090" {
		t.Fatalf("callback got %+v", p)
	}

	// Refreshes from the same peer are not "new".
	for i := 0; i < 5; i++ {
		peerAt(r, "a", ":9090", "192.168.1.7")
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh fired the callback: calls = %d", calls.Load())
	}

	// A different address is new.
	peerAt(r, "b", ":9090", "192.168.1.8")
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want 2", calls.Load())
	}

	// A RESTARTED peer (new id, same address) is new: it missed whatever was
	// sent while it was down.
	peerAt(r, "a-restarted", ":9090", "192.168.1.7")
	if calls.Load() != 3 {
		t.Fatalf("restart did not fire the callback: calls = %d", calls.Load())
	}
}

func TestOnNewPeerIsNotCalledWithTheRegistryLockHeld(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	done := make(chan struct{})
	r.SetOnNewPeer(func(Peer) {
		_ = r.Peers() // would deadlock if the registry lock were still held
		close(done)
	})

	go peerAt(r, "a", ":9090", "192.168.1.7")

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock: callback invoked while holding the registry lock")
	}
}

func TestRejectedBeaconsDoNotFireOnNewPeer(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	var calls atomic.Int32
	r.SetOnNewPeer(func(Peer) { calls.Add(1) })

	peerAt(r, "self", ":9090", "192.168.1.7") // our own beacon
	peerAt(r, "x", "bad-addr", "192.168.1.7") // malformed
	if calls.Load() != 0 {
		t.Fatalf("callback fired %d times for rejected beacons", calls.Load())
	}
}

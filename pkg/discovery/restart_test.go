package discovery

import (
	"fmt"
	"net"
	"testing"
)

func peerAt(r *Registry, id, addr string, ip string) {
	r.registerBeaconFrom(Beacon{ID: id, Addr: addr}, &net.UDPAddr{IP: net.ParseIP(ip), Port: 40000})
}

// A restarted peer gets a NEW random node id but listens on the SAME address.
// For the next PeerTTL (10 s) the registry used to hold both entries, so the
// sender delivered every clipboard item twice to one address (the receiver
// then correctly rejected the second as a replay). One address must map to
// exactly one peer, the newest.
func TestRestartedPeerReplacesItsStaleEntry(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")

	peerAt(r, "old-id", ":9090", "192.168.1.7")
	peerAt(r, "new-id", ":9090", "192.168.1.7") // same host:port, new process

	peers := r.Peers()
	if len(peers) != 1 {
		t.Fatalf("got %d entries for one address, want 1: %+v", len(peers), peers)
	}
	if peers[0].ID != "new-id" || peers[0].Addr != "192.168.1.7:9090" {
		t.Fatalf("stale entry kept instead of the restarted peer: %+v", peers[0])
	}
}

func TestDistinctAddressesRemainDistinctPeers(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")

	peerAt(r, "a", ":9090", "192.168.1.7") // host 1
	peerAt(r, "b", ":9090", "192.168.1.8") // host 2, same port
	peerAt(r, "c", ":9091", "192.168.1.7") // host 1, other port (a second daemon)

	if n := len(r.Peers()); n != 3 {
		t.Fatalf("got %d peers, want 3 distinct addresses", n)
	}
}

func TestRepeatedBeaconsFromOnePeerKeepOneEntry(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	for i := 0; i < 5; i++ {
		peerAt(r, "same-id", ":9090", "192.168.1.7")
	}
	if n := len(r.Peers()); n != 1 {
		t.Fatalf("got %d entries, want 1", n)
	}
}

// Whatever sequence of beacons arrives, the sender must never see two peers
// with the same address, and replacing a stale entry must not consume the
// MaxPeers budget.
func TestRegistryNeverHoldsTwoPeersForOneAddress(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")

	for restart := 0; restart < MaxPeers*3; restart++ {
		peerAt(r, fmt.Sprintf("gen-%d", restart), ":9090", "192.168.1.7")

		seen := map[string]bool{}
		for _, p := range r.Peers() {
			if seen[p.Addr] {
				t.Fatalf("restart %d: address %s listed twice: %+v", restart, p.Addr, r.Peers())
			}
			seen[p.Addr] = true
		}
	}
	if n := len(r.Peers()); n != 1 {
		t.Fatalf("one host restarted %d times left %d entries", MaxPeers*3, n)
	}

	// The table is still usable for other hosts afterwards.
	peerAt(r, "other", ":9090", "192.168.1.8")
	if n := len(r.Peers()); n != 2 {
		t.Fatalf("got %d peers", n)
	}
}

func TestReplacingAStaleEntryWorksWhenTheTableIsFull(t *testing.T) {
	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	for i := 0; i < MaxPeers; i++ {
		peerAt(r, fmt.Sprintf("p%d", i), ":9090", fmt.Sprintf("10.0.0.%d", i+1))
	}
	if n := len(r.Peers()); n != MaxPeers {
		t.Fatalf("setup: %d peers", n)
	}

	// A peer in the full table restarts: its replacement must be accepted
	// (it does not grow the table); a brand-new address must still be refused.
	peerAt(r, "restarted", ":9090", "10.0.0.1")
	found := false
	for _, p := range r.Peers() {
		if p.ID == "restarted" {
			found = true
		}
	}
	if !found {
		t.Fatal("a restarted peer was refused because the table was full")
	}
	peerAt(r, "new-host", ":9090", "10.9.9.9")
	if n := len(r.Peers()); n != MaxPeers {
		t.Fatalf("table grew past MaxPeers: %d", n)
	}
}

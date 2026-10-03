package discovery

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"testing"
	"time"
)

func freeUDPAddr(t *testing.T) string {
	t.Helper()

	addr, err := net.ResolveUDPAddr(
		"udp4",
		"127.0.0.1:0",
	)
	if err != nil {
		t.Fatalf("failed to resolve UDP address: %v", err)
	}

	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		t.Fatalf("failed to allocate UDP port: %v", err)
	}

	port := conn.LocalAddr().(*net.UDPAddr).Port

	if err := conn.Close(); err != nil {
		t.Fatalf("failed to close temporary UDP socket: %v", err)
	}

	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func waitForPeer(
	t *testing.T,
	registry *Registry,
	peerID string,
	timeout time.Duration,
) Peer {
	t.Helper()

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		for _, peer := range registry.Peers() {
			if peer.ID == peerID {
				return peer
			}
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf(
		"timed out waiting for peer %q; peers=%v",
		peerID,
		registry.Peers(),
	)

	return Peer{}
}

func TestBeaconJSONRoundTrip(t *testing.T) {
	t.Parallel()

	original := Beacon{
		ID:   "device-a",
		Addr: "127.0.0.1:12345",
	}

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("json.Marshal() failed: %v", err)
	}

	var decoded Beacon

	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() failed: %v", err)
	}

	if decoded.ID != original.ID {
		t.Fatalf(
			"ID mismatch: got %q, want %q",
			decoded.ID,
			original.ID,
		)
	}

	if decoded.Addr != original.Addr {
		t.Fatalf(
			"Addr mismatch: got %q, want %q",
			decoded.Addr,
			original.Addr,
		)
	}
}

func TestRegistryRejectsOwnBeacon(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(
		"device-a",
		"127.0.0.1:9090",
		"127.0.0.1:9999",
		"127.0.0.1:9999",
	)

	registry.registerBeacon(Beacon{
		ID:   "device-a",
		Addr: "127.0.0.1:9090",
	})

	peers := registry.Peers()

	if len(peers) != 0 {
		t.Fatalf(
			"registry added its own beacon: got %v",
			peers,
		)
	}
}

func TestRegistryRegistersPeer(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(
		"device-a",
		"127.0.0.1:9090",
		"127.0.0.1:9999",
		"127.0.0.1:9999",
	)

	registry.registerBeacon(Beacon{
		ID:   "device-b",
		Addr: "127.0.0.1:9091",
	})

	peers := registry.Peers()

	if len(peers) != 1 {
		t.Fatalf(
			"unexpected peer count: got %d, want 1",
			len(peers),
		)
	}

	peer := peers[0]

	if peer.ID != "device-b" {
		t.Fatalf(
			"peer ID mismatch: got %q, want %q",
			peer.ID,
			"device-b",
		)
	}

	if peer.Addr != "127.0.0.1:9091" {
		t.Fatalf(
			"peer address mismatch: got %q, want %q",
			peer.Addr,
			"127.0.0.1:9091",
		)
	}

	if peer.LastSeen.IsZero() {
		t.Fatal("LastSeen was not populated")
	}
}

func TestRegistryUpdatesLastSeen(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(
		"device-a",
		"127.0.0.1:9090",
		"127.0.0.1:9999",
		"127.0.0.1:9999",
	)

	firstSeen := time.Now().Add(-time.Second)

	registry.mu.Lock()
	registry.peers["device-b"] = Peer{
		ID:       "device-b",
		Addr:     "127.0.0.1:9091",
		LastSeen: firstSeen,
	}
	registry.mu.Unlock()

	registry.registerBeacon(Beacon{
		ID:   "device-b",
		Addr: "127.0.0.1:9091",
	})

	peers := registry.Peers()

	if len(peers) != 1 {
		t.Fatalf(
			"unexpected peer count: got %d, want 1",
			len(peers),
		)
	}

	if !peers[0].LastSeen.After(firstSeen) {
		t.Fatalf(
			"LastSeen was not updated: got %v, previous %v",
			peers[0].LastSeen,
			firstSeen,
		)
	}
}

func TestRegistrySweepsExpiredPeers(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(
		"device-a",
		"127.0.0.1:9090",
		"127.0.0.1:9999",
		"127.0.0.1:9999",
	)

	now := time.Now()

	registry.mu.Lock()

	registry.peers["expired-peer"] = Peer{
		ID:       "expired-peer",
		Addr:     "127.0.0.1:9091",
		LastSeen: now.Add(-PeerTTL - time.Second),
	}

	registry.peers["active-peer"] = Peer{
		ID:       "active-peer",
		Addr:     "127.0.0.1:9092",
		LastSeen: now.Add(-time.Second),
	}

	registry.mu.Unlock()

	registry.sweep(now)

	peers := registry.Peers()

	if len(peers) != 1 {
		t.Fatalf(
			"unexpected peer count after sweep: got %d, want 1",
			len(peers),
		)
	}

	if peers[0].ID != "active-peer" {
		t.Fatalf(
			"wrong peer remained after sweep: got %q",
			peers[0].ID,
		)
	}
}

func TestRegistryRejectsMalformedBeacon(t *testing.T) {
	t.Parallel()

	registry := NewRegistry(
		"device-a",
		"127.0.0.1:9090",
		"127.0.0.1:9999",
		"127.0.0.1:9999",
	)

	invalidBeacons := []Beacon{
		{
			ID:   "",
			Addr: "127.0.0.1:9091",
		},
		{
			ID:   "device-b",
			Addr: "",
		},
	}

	for _, beacon := range invalidBeacons {
		registry.registerBeacon(beacon)
	}

	if peers := registry.Peers(); len(peers) != 0 {
		t.Fatalf(
			"invalid beacons were registered: %v",
			peers,
		)
	}
}

func TestRegistryDiscoveryBetweenTwoInstances(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	addrA := freeUDPAddr(t)
	addrB := freeUDPAddr(t)

	tcpAddrA := "127.0.0.1:19090"
	tcpAddrB := "127.0.0.1:19091"

	// The two registries use different ephemeral UDP ports.
	//
	// This deliberately avoids:
	//
	//     127.0.0.1:9999
	//
	// for both instances, so the test never depends on
	// SO_REUSEPORT or other OS-specific socket behavior.

	registryA := NewRegistry(
		"device-a",
		tcpAddrA,
		addrA,
		addrB,
	)

	registryB := NewRegistry(
		"device-b",
		tcpAddrB,
		addrB,
		addrA,
	)

	if err := registryA.Start(ctx); err != nil {
		t.Fatalf("registry A failed to start: %v", err)
	}

	defer registryA.Close()

	if err := registryB.Start(ctx); err != nil {
		t.Fatalf("registry B failed to start: %v", err)
	}

	defer registryB.Close()

	peerA := waitForPeer(
		t,
		registryA,
		"device-b",
		2*time.Second,
	)

	peerB := waitForPeer(
		t,
		registryB,
		"device-a",
		2*time.Second,
	)

	if peerA.ID != "device-b" {
		t.Fatalf(
			"registry A discovered wrong peer: %q",
			peerA.ID,
		)
	}

	if peerB.ID != "device-a" {
		t.Fatalf(
			"registry B discovered wrong peer: %q",
			peerB.ID,
		)
	}

	if peerA.Addr != tcpAddrB {
		t.Fatalf(
			"registry A discovered wrong TCP address: got %q, want %q",
			peerA.Addr,
			tcpAddrB,
		)
	}

	if peerB.Addr != tcpAddrA {
		t.Fatalf(
			"registry B discovered wrong TCP address: got %q, want %q",
			peerB.Addr,
			tcpAddrA,
		)
	}
}

// TestRegisterBeaconFromUsesPacketSourceIP guards against the bug where the
// advertised address (e.g. ":9090" from `-listen :9090`) was stored verbatim
// and later dialed, making every node dial itself instead of the peer.
func TestRegisterBeaconFromUsesPacketSourceIP(t *testing.T) {
	tests := []struct {
		name       string
		advertised string
		want       string
		wantOK     bool
	}{
		{"wildcard host", ":9090", "192.168.1.50:9090", true},
		{"unspecified ipv4", "0.0.0.0:9090", "192.168.1.50:9090", true},
		{"spoofed third-party host is ignored", "8.8.8.8:9090", "192.168.1.50:9090", true},
		{"port zero rejected", ":0", "", false},
		{"non-numeric port rejected", ":http", "", false},
		{"missing port rejected", "192.168.1.50", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRegistry("self", ":9090", ":0", "127.0.0.1:1")
			r.registerBeaconFrom(
				Beacon{ID: "peer", Addr: tt.advertised},
				&net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 40000},
			)

			peers := r.Peers()
			if !tt.wantOK {
				if len(peers) != 0 {
					t.Fatalf("expected beacon to be rejected, got %+v", peers)
				}
				return
			}
			if len(peers) != 1 || peers[0].Addr != tt.want {
				t.Fatalf("got %+v, want addr %q", peers, tt.want)
			}
		})
	}
}

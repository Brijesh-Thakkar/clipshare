package discovery

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

var cheapParams = clipcrypto.Params{Time: 1, MemoryKiB: 64, Threads: 1}

func authFor(t *testing.T, password string) *clipcrypto.BeaconAuth {
	t.Helper()
	c, err := clipcrypto.NewCipherWithParams(password, cheapParams)
	if err != nil {
		t.Fatal(err)
	}
	return c.BeaconAuth()
}

// legacyAuthFor plays a pre-v3 peer: it signs with the previous version's beacon key.
func legacyAuthFor(t *testing.T, password string) *clipcrypto.BeaconAuth {
	t.Helper()
	c, err := clipcrypto.NewCipherWithParams(password, cheapParams)
	if err != nil {
		t.Fatal(err)
	}
	return c.LegacyBeaconAuth()
}

func signed(a Authenticator, id, addr string, ts time.Time) Beacon {
	b := Beacon{ID: id, Addr: addr, TS: ts.Unix(), Proto: int(protocol.Version)}
	b.MAC = hex.EncodeToString(a.Sign(b.signingInput()))
	return b
}

var lanSrc = &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 40000}

func TestParseBeaconRejectsHostileInput(t *testing.T) {
	long := strings.Repeat("a", maxFieldLen+1)
	cases := map[string]string{
		"empty":           ``,
		"not json":        `hello`,
		"json array":      `[1,2,3]`,
		"empty id":        `{"id":"","addr":":9090"}`,
		"empty addr":      `{"id":"x","addr":""}`,
		"control char id": "{\"id\":\"a\\nb\",\"addr\":\":9090\"}",
		"long id":         fmt.Sprintf(`{"id":%q,"addr":":9090"}`, long),
		"long addr":       fmt.Sprintf(`{"id":"x","addr":%q}`, long),
		"huge":            `{"id":"x","addr":":9090","pad":"` + strings.Repeat("z", maxBeaconSize) + `"}`,
		"wrong types":     `{"id":5,"addr":true}`,
		"long mac":        fmt.Sprintf(`{"id":"x","addr":":1","mac":%q}`, strings.Repeat("0", 200)),
		"null byte":       "{\"id\":\"a\\u0000\",\"addr\":\":1\"}",
	}
	for name, in := range cases {
		if _, err := parseBeacon([]byte(in)); err == nil {
			t.Errorf("%s: accepted %q", name, in)
		}
	}

	if _, err := parseBeacon([]byte(`{"id":"node1","addr":":9090"}`)); err != nil {
		t.Fatalf("valid beacon rejected: %v", err)
	}
}

func TestAuthenticatedRegistryRejectsForgeries(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := authFor(t, "shared")

	newVictim := func() *Registry {
		r := NewRegistry("victim", ":9090", ":0", "127.0.0.1:9")
		r.now = func() time.Time { return now }
		r.SetAuthenticator(authFor(t, "shared"))
		return r
	}

	t.Run("valid beacon accepted", func(t *testing.T) {
		r := newVictim()
		r.registerBeaconFrom(signed(good, "peer", ":9090", now), lanSrc)
		if len(r.Peers()) != 1 {
			t.Fatal("legit beacon dropped")
		}
	})

	forged := map[string]Beacon{
		"no mac":         {ID: "evil", Addr: ":9090", TS: now.Unix()},
		"garbage mac":    {ID: "evil", Addr: ":9090", TS: now.Unix(), MAC: "zzzz"},
		"wrong password": signed(authFor(t, "attacker-guess"), "evil", ":9090", now),
		"stale":          signed(good, "peer", ":9090", now.Add(-2*time.Minute)),
		"future":         signed(good, "peer", ":9090", now.Add(2*time.Minute)),
	}
	tampered := signed(good, "peer", ":9090", now)
	tampered.Addr = ":6666" // attacker retargets the port of a real beacon
	forged["tampered addr"] = tampered
	swapped := signed(good, "peer", ":9090", now)
	swapped.ID = "other"
	forged["tampered id"] = swapped

	for name, b := range forged {
		r := newVictim()
		r.registerBeaconFrom(b, lanSrc)
		if n := len(r.Peers()); n != 0 {
			t.Errorf("%s: forged beacon registered (%d peers)", name, n)
		}
	}
}

func TestPeerTableIsBounded(t *testing.T) {
	r := NewRegistry("victim", ":9090", ":0", "127.0.0.1:9")
	// Many DISTINCT peers (distinct source addresses). The registry identifies a
	// peer by address, so the same address with many ids is one peer, not many;
	// see restart_test.go.
	spoof := func(i int) *net.UDPAddr {
		return &net.UDPAddr{IP: net.IPv4(10, 1, byte(i>>8), byte(i)), Port: 40000}
	}
	for i := 0; i < MaxPeers*3; i++ {
		r.registerBeaconFrom(Beacon{ID: fmt.Sprintf("spoof-%d", i), Addr: ":9090"}, spoof(i))
	}
	if n := len(r.Peers()); n != MaxPeers {
		t.Fatalf("peers = %d, want capped at %d", n, MaxPeers)
	}
	// Known peers can still refresh when the table is full.
	r.registerBeaconFrom(Beacon{ID: "spoof-0", Addr: ":9091"}, spoof(0))
	if n := len(r.Peers()); n != MaxPeers {
		t.Fatalf("peers = %d after refresh", n)
	}
}

func TestBadSourceAddressesIgnored(t *testing.T) {
	r := NewRegistry("victim", ":9090", ":0", "127.0.0.1:9")
	for _, ip := range []string{"0.0.0.0", "224.0.0.1", "ff02::1"} {
		r.registerBeaconFrom(Beacon{ID: "x", Addr: ":9090"}, &net.UDPAddr{IP: net.ParseIP(ip), Port: 1})
	}
	r.registerBeaconFrom(Beacon{ID: "x", Addr: ":9090"}, nil)
	if len(r.Peers()) != 0 {
		t.Fatal("beacon from unusable source registered")
	}
}

// End to end over a real UDP socket: an attacker without the password sends
// forged, oversized and malformed datagrams to a running authenticated
// registry. The registry must stay alive, learn nothing, and still accept
// a genuine peer afterwards.
func TestHostileBeaconsOverRealSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	victim := NewRegistry("victim", "127.0.0.1:9090", "127.0.0.1:0", "127.0.0.1:9")
	victim.SetAuthenticator(authFor(t, "shared"))
	if err := victim.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer victim.Close()

	victim.mu.RLock()
	target := victim.conn.LocalAddr().(*net.UDPAddr)
	victim.mu.RUnlock()

	atk, err := net.DialUDP("udp4", nil, target)
	if err != nil {
		t.Fatal(err)
	}
	defer atk.Close()

	forged, _ := json.Marshal(Beacon{ID: "evil", Addr: "127.0.0.1:6666"})
	for _, pkt := range [][]byte{
		forged,
		[]byte("garbage"),
		[]byte(strings.Repeat("A", 60000)), // near max UDP datagram
		{},
		[]byte(`{"id":"x`),
	} {
		_, _ = atk.Write(pkt)
	}
	// Do NOT sleep and then assert "no peers": that also holds when the hostile
	// datagrams were never processed. The registry reads one UDP socket in order,
	// so a genuine beacon sent AFTER them can only be registered after every
	// hostile datagram has been processed. Wait for that positive event, then
	// require that the genuine peer is the ONLY one: anything a hostile datagram
	// managed to register would be present by now.
	genuine, _ := json.Marshal(signed(authFor(t, "shared"), "friend", "127.0.0.1:7000", time.Now()))
	_, _ = atk.Write(genuine)

	deadline := time.Now().Add(5 * time.Second)
	for {
		found := false
		for _, p := range victim.Peers() {
			found = found || p.ID == "friend"
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("registry stopped working after hostile input (genuine beacon never registered)")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ps := victim.Peers()
	if len(ps) != 1 || ps[0].ID != "friend" {
		t.Fatalf("hostile datagrams registered peers: %+v", ps)
	}
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

// Two real registries exchanging real (signed) beacons over loopback UDP,
// plus a third with the wrong password that must never be learned.
func TestSignedBeaconsRoundTripBetweenRegistries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pa, pb, pe := freeUDPPort(t), freeUDPPort(t), freeUDPPort(t)
	addr := func(p int) string { return fmt.Sprintf("127.0.0.1:%d", p) }

	// a and evil both announce to b; b announces to a.
	a := NewRegistry("a", "127.0.0.1:7001", addr(pa), addr(pb))
	evil := NewRegistry("evil", "127.0.0.1:7666", addr(pe), addr(pb))
	b := NewRegistry("b", "127.0.0.1:7002", addr(pb), addr(pa))
	a.SetAuthenticator(authFor(t, "shared"))
	evil.SetAuthenticator(authFor(t, "wrong-password"))
	b.SetAuthenticator(authFor(t, "shared"))

	for _, r := range []*Registry{b, a, evil} {
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer r.Close()
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ps := b.Peers(); len(ps) == 1 && ps[0].ID == "a" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("b never learned a (or learned evil): %+v", b.Peers())
}

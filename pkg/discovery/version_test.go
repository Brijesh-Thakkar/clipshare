package discovery

import (
	"context"
	"encoding/hex"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

type incompat struct {
	mu      sync.Mutex
	reports []string
}

func (i *incompat) record(host, reason string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.reports = append(i.reports, host+": "+reason)
}

func (i *incompat) all() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.reports...)
}

func authedRegistry(t *testing.T, now time.Time) (*Registry, *incompat) {
	t.Helper()
	r := NewRegistry("victim", ":9090", ":0", "127.0.0.1:9")
	r.now = func() time.Time { return now }
	r.SetAuthenticator(authFor(t, "shared"))
	r.SetLegacyAuthenticator(legacyAuthFor(t, "shared"))
	rec := &incompat{}
	r.SetOnIncompatible(rec.record)
	return r, rec
}

func TestBeaconCarriesAndSignsTheProtocolVersion(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := authFor(t, "shared")
	r, rec := authedRegistry(t, now)

	b := signed(good, "peer", ":9090", now)
	if b.Proto != int(protocol.Version) {
		t.Fatalf("test helper does not stamp the version: %+v", b)
	}
	r.registerBeaconFrom(b, lanSrc)
	if len(r.Peers()) != 1 || len(rec.all()) != 0 {
		t.Fatalf("a same-version beacon must register silently: peers=%v reports=%v", r.Peers(), rec.all())
	}

	// The version is covered by the MAC: changing it invalidates the beacon.
	forged := signed(good, "peer2", ":9091", now)
	forged.Proto = 99
	r2, rec2 := authedRegistry(t, now)
	r2.registerBeaconFrom(forged, lanSrc)
	if len(r2.Peers()) != 0 || len(rec2.all()) != 0 {
		t.Fatalf("a beacon whose version was altered after signing was acted on: peers=%v reports=%v", r2.Peers(), rec2.all())
	}
}

// An authentic beacon from another protocol version is not registered, but the operator
// is told, with the direction of the mismatch.
func TestAuthenticIncompatibleBeaconsAreReportedNotRegistered(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := authFor(t, "shared")

	for name, tc := range map[string]struct {
		proto int
		want  string
	}{
		"newer peer": {int(protocol.Version) + 1, "NEWER"},
		"older peer": {int(protocol.Version) - 1, "OLDER"},
	} {
		r, rec := authedRegistry(t, now)
		b := Beacon{ID: "p", Addr: ":9090", TS: now.Unix(), Proto: tc.proto}
		b.MAC = hex.EncodeToString(good.Sign(b.signingInput()))

		r.registerBeaconFrom(b, lanSrc)

		if len(r.Peers()) != 0 {
			t.Errorf("%s: registered", name)
		}
		reps := rec.all()
		if len(reps) != 1 || !strings.Contains(reps[0], tc.want) || !strings.HasPrefix(reps[0], "192.168.1.50:") {
			t.Errorf("%s: reports = %v, want one containing %q for the source host", name, reps, tc.want)
		}
	}
}

// A pre-v3 peer signs the old way (no version field). It must still be recognised, with
// authentication, as an older peer, which is what makes "upgrade it" trustworthy.
func TestPreV3BeaconIsRecognisedAsOlder(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r, rec := authedRegistry(t, now)

	old := Beacon{ID: "legacy", Addr: ":9090", TS: now.Unix()} // no Proto
	old.MAC = hex.EncodeToString(legacyAuthFor(t, "shared").Sign(old.legacySigningInput()))
	r.registerBeaconFrom(old, lanSrc)

	if len(r.Peers()) != 0 {
		t.Fatal("a pre-v3 peer was registered")
	}
	reps := rec.all()
	if len(reps) != 1 || !strings.Contains(reps[0], "OLDER") || !strings.Contains(reps[0], "before version 3") {
		t.Fatalf("reports = %v", reps)
	}
}

// Only someone holding the password can make the operator see an "incompatible peer"
// report: the report must not be forgeable by any LAN host.
func TestForgedOrStaleVersionBeaconsProduceNoReport(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := authFor(t, "shared")
	other := authFor(t, "attacker-password")

	cases := map[string]Beacon{}

	b := Beacon{ID: "p", Addr: ":9090", TS: now.Unix(), Proto: 2}
	b.MAC = hex.EncodeToString(other.Sign(b.signingInput()))
	cases["wrong password, claims older"] = b

	l := Beacon{ID: "p", Addr: ":9090", TS: now.Unix()}
	l.MAC = hex.EncodeToString(legacyAuthFor(t, "attacker-password").Sign(l.legacySigningInput()))
	cases["wrong password, legacy format"] = l

	st := Beacon{ID: "p", Addr: ":9090", TS: now.Add(-5 * time.Minute).Unix(), Proto: 2}
	st.MAC = hex.EncodeToString(good.Sign(st.signingInput()))
	cases["stale but authentic"] = st

	stl := Beacon{ID: "p", Addr: ":9090", TS: now.Add(-5 * time.Minute).Unix()}
	stl.MAC = hex.EncodeToString(legacyAuthFor(t, "shared").Sign(stl.legacySigningInput()))
	cases["stale legacy"] = stl

	cases["unsigned claim"] = Beacon{ID: "p", Addr: ":9090", Proto: 2}

	for name, bc := range cases {
		r, rec := authedRegistry(t, now)
		r.registerBeaconFrom(bc, lanSrc)
		if len(r.Peers()) != 0 || len(rec.all()) != 0 {
			t.Errorf("%s: peers=%v reports=%v", name, r.Peers(), rec.all())
		}
	}
}

// Over a real UDP socket and a real second registry: a peer announcing itself with the
// pre-v3 format must trigger the report on the receiving daemon.
func TestOldFormatBeaconOverRealSocketIsReported(t *testing.T) {
	r := NewRegistry("victim", "127.0.0.1:9090", "127.0.0.1:0", "127.0.0.1:9")
	r.SetAuthenticator(authFor(t, "shared"))
	r.SetLegacyAuthenticator(legacyAuthFor(t, "shared"))
	rec := &incompat{}
	got := make(chan struct{}, 1)
	r.SetOnIncompatible(func(h, why string) {
		rec.record(h, why)
		select {
		case got <- struct{}{}:
		default:
		}
	})

	ctx, cancel := contextWithCancel(t)
	defer cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	r.mu.RLock()
	target := r.conn.LocalAddr().(*net.UDPAddr)
	r.mu.RUnlock()

	c, err := net.DialUDP("udp4", nil, target)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	old := Beacon{ID: "legacy", Addr: "127.0.0.1:7000", TS: time.Now().Unix()}
	old.MAC = hex.EncodeToString(legacyAuthFor(t, "shared").Sign(old.legacySigningInput()))
	data := []byte(`{"id":"legacy","addr":"127.0.0.1:7000","ts":` + itoa(old.TS) + `,"mac":"` + old.MAC + `"}`)
	if _, err := c.Write(data); err != nil {
		t.Fatal(err)
	}

	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the pre-v3 beacon was never reported")
	}
	if len(r.Peers()) != 0 {
		t.Fatal("registered a pre-v3 peer")
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func contextWithCancel(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	return context.WithCancel(context.Background())
}

// The CURRENT key must not be accepted as a pre-v3 signature: a beacon signed with the v3
// key over the v2 signing format is not an "older peer", it is nothing.
func TestCurrentKeyOverTheLegacyFormatIsNotRecognised(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r, rec := authedRegistry(t, now)

	b := Beacon{ID: "p", Addr: ":9090", TS: now.Unix()}
	b.MAC = hex.EncodeToString(authFor(t, "shared").Sign(b.legacySigningInput()))
	r.registerBeaconFrom(b, lanSrc)

	if len(r.Peers()) != 0 || len(rec.all()) != 0 {
		t.Fatalf("peers=%v reports=%v", r.Peers(), rec.all())
	}
}

// Without a legacy authenticator nothing about old peers can be established.
func TestNoLegacyAuthenticatorMeansNoLegacyRecognition(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r := NewRegistry("victim", ":9090", ":0", "127.0.0.1:9")
	r.now = func() time.Time { return now }
	r.SetAuthenticator(authFor(t, "shared"))
	rec := &incompat{}
	r.SetOnIncompatible(rec.record)

	old := Beacon{ID: "legacy", Addr: ":9090", TS: now.Unix()}
	old.MAC = hex.EncodeToString(legacyAuthFor(t, "shared").Sign(old.legacySigningInput()))
	r.registerBeaconFrom(old, lanSrc)

	if len(rec.all()) != 0 || len(r.Peers()) != 0 {
		t.Fatalf("reports=%v peers=%v", rec.all(), r.Peers())
	}
}

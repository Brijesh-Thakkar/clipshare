package discovery

import (
	"encoding/hex"
	"strings"
	"sync"
	"testing"
	"time"
)

type unusable struct {
	mu   sync.Mutex
	got  []string
	kind []UnusableKind
}

func (u *unusable) record(host string, k UnusableKind, detail string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.got = append(u.got, host+": "+detail)
	u.kind = append(u.kind, k)
}

func (u *unusable) snapshot() ([]string, []UnusableKind) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.got...), append([]UnusableKind(nil), u.kind...)
}

func registryWithUnusable(t *testing.T, now time.Time) (*Registry, *unusable) {
	t.Helper()
	r, _ := authedRegistry(t, now)
	u := &unusable{}
	r.SetOnUnusable(u.record)
	return r, u
}

// A peer that knows the password but whose clock is outside the freshness window used to be dropped without a
// word, so two machines with drifted clocks never found each other and nothing said why. It is now reported with
// the measured skew and its direction.
func TestAnAuthenticBeaconFromADriftedClockIsReportedWithItsSkew(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := authFor(t, "shared")

	for name, tc := range map[string]struct {
		skew time.Duration
		want string
	}{
		"peer clock behind": {-5 * time.Minute, "behind"},
		"peer clock ahead":  {7 * time.Minute, "ahead"},
	} {
		r, u := registryWithUnusable(t, now)
		b := signed(good, "peer", ":9090", now.Add(tc.skew))
		r.registerBeaconFrom(b, lanSrc)

		if len(r.Peers()) != 0 {
			t.Errorf("%s: registered", name)
		}
		got, kinds := u.snapshot()
		if len(got) != 1 || kinds[0] != KindClockSkew || !strings.Contains(got[0], tc.want) || !strings.HasPrefix(got[0], "192.168.1.50: ") {
			t.Errorf("%s: reports = %v %v, want one clock-skew report for the source host mentioning %q", name, got, kinds, tc.want)
		}
		if len(got) == 1 && !strings.Contains(got[0], "minute") && !strings.Contains(got[0], "s ") {
			t.Errorf("%s: the report does not state the size of the skew: %q", name, got[0])
		}
	}
}

// A beacon that parses but fails authentication is what a peer with a DIFFERENT PASSWORD sends (or a stranger).
func TestABeaconThatFailsAuthenticationIsReported(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r, u := registryWithUnusable(t, now)

	b := Beacon{ID: "p", Addr: ":9090", TS: now.Unix(), Proto: 3}
	b.MAC = hex.EncodeToString(authFor(t, "a different password").Sign(b.signingInput()))
	r.registerBeaconFrom(b, lanSrc)

	got, kinds := u.snapshot()
	if len(r.Peers()) != 0 || len(got) != 1 || kinds[0] != KindBadAuth {
		t.Fatalf("peers=%v reports=%v %v", r.Peers(), got, kinds)
	}
}

// Nothing is reported for a good beacon, and the two existing outcomes keep their own report.
func TestAcceptedBeaconsAndIncompatibleOnesAreNotReportedAsUnusable(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	good := authFor(t, "shared")
	r, u := registryWithUnusable(t, now)

	r.registerBeaconFrom(signed(good, "ok", ":9090", now), lanSrc)
	old := Beacon{ID: "old", Addr: ":9091", TS: now.Unix(), Proto: 2}
	old.MAC = hex.EncodeToString(good.Sign(old.signingInput()))
	r.registerBeaconFrom(old, lanSrc)

	if got, _ := u.snapshot(); len(got) != 0 {
		t.Fatalf("reported: %v", got)
	}
}

// Malformed beacons (no id, no address, unsigned) are noise, not a misconfigured peer.
func TestMalformedBeaconsAreNotReported(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r, u := registryWithUnusable(t, now)
	r.registerBeaconFrom(Beacon{ID: "p", Addr: ":9090", Proto: 3}, lanSrc)                    // unsigned
	r.registerBeaconFrom(Beacon{ID: "p", Addr: ":9090", Proto: 3, MAC: "zz-not-hex"}, lanSrc) // MAC is not hex
	if got, _ := u.snapshot(); len(got) != 0 {
		t.Fatalf("reported noise: %v", got)
	}
}

// A genuine peer that cannot be added because the table is full will never receive this node's copies. The node used to
// refuse it in silence.
func TestAPeerRefusedBecauseTheTableIsFullIsReported(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	r, u := registryWithUnusable(t, now)
	for i := 0; i < MaxPeers; i++ {
		r.registerBeacon(Beacon{ID: "p" + string(rune('A'+i/26)) + string(rune('a'+i%26)), Addr: "10.1.0." + itoa(int64(i+1)) + ":9090"})
	}
	if len(r.Peers()) != MaxPeers {
		t.Fatalf("setup: %d peers", len(r.Peers()))
	}

	r.registerBeaconFrom(signed(authFor(t, "shared"), "one-too-many", ":9090", now), lanSrc)

	got, kinds := u.snapshot()
	if len(r.Peers()) != MaxPeers || len(got) != 1 || kinds[0] != KindPeerTableFull {
		t.Fatalf("peers=%d reports=%v %v", len(r.Peers()), got, kinds)
	}
}

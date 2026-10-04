package e2e

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// What a user experiences when a machine's clock is more than 60 s off. This daemon has no UI: a log line is the only
// way the user can learn why two machines never find each other. An authenticated beacon whose timestamp is outside
// the freshness window used to be dropped WITHOUT any log line (the papercut this test used to pin); it is now reported
// at WARN with the measured skew and its direction, and the fix to make is named in the line.
//
// Ordered, not timed: the daemon is made to HOLD a copy (its log says no peer is known) after the drifted
// beacons were sent; a correctly timed beacon from the same peer then makes the held item arrive.
func TestBeaconsFromADriftedClockAreReportedWithTheSkew(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", tcp, udp, freeUDPPort(t))

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			msg, err := protocol.ReadMessage(c, protocol.MaxPayloadSize)
			c.Close()
			if err != nil {
				continue
			}
			if item, _, _, err := wire.OpenItem(cipher, msg); err == nil {
				got <- string(item.Data)
			}
		}
	}()

	conn, err := net.Dial("udp4", fmt.Sprintf("127.0.0.1:%d", udp))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	beacon := func(ts time.Time) {
		b := struct {
			ID    string `json:"id"`
			Addr  string `json:"addr"`
			Proto int    `json:"proto"`
			TS    int64  `json:"ts"`
			MAC   string `json:"mac"`
		}{ID: "drifted-peer", Addr: ln.Addr().String(), Proto: int(protocol.Version), TS: ts.Unix()}
		in := fmt.Sprintf("clipshare-beacon-v3|%d:%s|%d:%s|%d|%d", len(b.ID), b.ID, len(b.Addr), b.Addr, b.TS, b.Proto)
		b.MAC = hex.EncodeToString(cipher.BeaconAuth().Sign([]byte(in)))
		raw, _ := json.Marshal(b)
		if _, err := conn.Write(raw); err != nil {
			t.Fatal(err)
		}
	}

	for _, skew := range []time.Duration{-5 * time.Minute, 5 * time.Minute} {
		for i := 0; i < 3; i++ {
			beacon(time.Now().Add(skew)) // genuinely signed with the right password, but the clock is way off
		}
	}

	a.setClip(t, "copied while the only known peer has a drifted clock")
	eventually(t, "the daemon to hold the copy (no peer known)", 15*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "holding clipboard item until a peer is reachable") &&
			strings.Contains(a.logs.String(), "peers_known=0")
	})

	// The user is told, at the default level, which machine's clock is which way off.
	eventually(t, "the daemon to report the clock mismatch", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "clock mismatch")
	})
	var warn string
	for _, line := range strings.Split(a.logs.String(), "\n") {
		if strings.Contains(line, "clock mismatch") {
			warn = line
		}
	}
	for _, want := range []string{"level=WARN", "peer=127.0.0.1", "minutes", "NTP"} {
		if !strings.Contains(warn, want) {
			t.Fatalf("the clock-mismatch warning lacks %q: %s", want, warn)
		}
	}
	if strings.Contains(a.logs.String(), "behind") == strings.Contains(a.logs.String(), "ahead of") {
		// both directions were sent; the throttle keeps one line per host and kind, so exactly one direction is named
		t.Fatalf("expected the warning to name one direction:\n%s", warn)
	}

	// Control: the same peer with a correct clock is found, and the held copy arrives.
	beacon(time.Now())
	select {
	case s := <-got:
		if s != "copied while the only known peer has a drifted clock" {
			t.Fatalf("got %q", s)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("a correctly timed beacon did not make the peer reachable; logs:\n%s", a.logs.String())
	}
}

// A peer with a DIFFERENT PASSWORD sends beacons that parse but do not verify. That used to vanish; it is now reported
// (throttled) with the likely cause, because "the other machine has a different password" is the commonest reason two
// machines never find each other.
func TestABeaconFromAMachineWithAnotherPasswordIsReported(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", tcp, udp, freeUDPPort(t))

	other, err := clipcrypto.NewCipher("a different password")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("udp4", fmt.Sprintf("127.0.0.1:%d", udp))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	b := struct {
		ID    string `json:"id"`
		Addr  string `json:"addr"`
		Proto int    `json:"proto"`
		TS    int64  `json:"ts"`
		MAC   string `json:"mac"`
	}{ID: "someone", Addr: "127.0.0.1:9", Proto: int(protocol.Version), TS: time.Now().Unix()}
	in := fmt.Sprintf("clipshare-beacon-v3|%d:%s|%d:%s|%d|%d", len(b.ID), b.ID, len(b.Addr), b.Addr, b.TS, b.Proto)
	b.MAC = hex.EncodeToString(other.BeaconAuth().Sign([]byte(in)))
	raw, _ := json.Marshal(b)
	for i := 0; i < 5; i++ { // five beacons: the throttle must turn them into one line
		if _, err := conn.Write(raw); err != nil {
			t.Fatal(err)
		}
	}

	eventually(t, "the daemon to report the failed authentication", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "failed authentication")
	})
	if n := strings.Count(a.logs.String(), "failed authentication"); n != 1 {
		t.Fatalf("%d reports for one host and kind (want 1: throttled):\n%s", n, a.logs.String())
	}
	if !strings.Contains(a.logs.String(), "different password") || !strings.Contains(a.logs.String(), "level=WARN") {
		t.Fatalf("the report lacks the likely cause or the WARN level:\n%s", a.logs.String())
	}
}

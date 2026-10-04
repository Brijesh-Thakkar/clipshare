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

// What a user experiences when a machine's clock is more than 60 s off. This test PINS the current behaviour,
// which is a known papercut (docs/DECISIONS.md, "clock drift"): an authenticated beacon whose timestamp is
// outside the freshness window is dropped WITHOUT any log line, so the machines never find each other and
// nothing says why. When that is fixed (a warning naming the skew), this test is the one to change.
//
// Ordered, not timed: the daemon is made to HOLD a copy (its log says no peer is known) after the drifted
// beacons were sent; a correctly timed beacon from the same peer then makes the held item arrive.
func TestBeaconsFromADriftedClockAreIgnoredSilently(t *testing.T) {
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

	// The papercut, pinned: the user is told nothing, at any level up to debug.
	for _, line := range strings.Split(a.logs.String(), "\n") {
		l := strings.ToLower(line)
		if strings.Contains(l, "polling instead") {
			continue // this node runs on a fake display: its own, unrelated, mode warning
		}
		if strings.Contains(l, "level=warn") || strings.Contains(l, "level=error") || strings.Contains(l, "clock") || strings.Contains(l, "drift") || strings.Contains(l, "skew") {
			t.Fatalf("the daemon now says something about the drifted peer (good: fix the papercut and update this test): %s", line)
		}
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

package e2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

func textClip(s string) clipboard.Item {
	return clipboard.Item{Data: []byte(s), Format: clipboard.FormatText}
}

// announce sends the daemon a genuinely signed beacon for a peer at addr.
func announce(t *testing.T, cipher *clipcrypto.Cipher, daemonUDP int, id, addr string) {
	t.Helper()
	conn, err := net.Dial("udp4", fmt.Sprintf("127.0.0.1:%d", daemonUDP))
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
	}{ID: id, Addr: addr, Proto: int(protocol.Version), TS: time.Now().Unix()}
	in := fmt.Sprintf("clipshare-beacon-v3|%d:%s|%d:%s|%d|%d", len(b.ID), b.ID, len(b.Addr), b.Addr, b.TS, b.Proto)
	b.MAC = hex.EncodeToString(cipher.BeaconAuth().Sign([]byte(in)))
	raw, _ := json.Marshal(b)
	if _, err := conn.Write(raw); err != nil {
		t.Fatal(err)
	}
}

// RECEIVER side: a real daemon tells the sender what it did. The first delivery is acknowledged as applied; the very
// same message again is a replay, refused AFTER authentication, so the sender gets an authenticated rejection with the
// code and a reason. A message with the wrong password gets no reply at all (it is not provably from a password holder).
func TestADaemonAcknowledgesWhatItDidWithAMessage(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	b := startLoopbackNode(t, bin, dir, "b", tcp, udp, freeUDPPort(t))
	addr := "127.0.0.1:" + strconv.Itoa(tcp)

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	me := clipcrypto.SenderID{7, 7, 7, 7, 7, 7, 7, 7}
	msg, err := wire.SealItem(cipher, me, textClip("hello via ack"), wire.CopyNow())
	if err != nil {
		t.Fatal(err)
	}

	ask := func(m protocol.Message) *wire.Ack {
		t.Helper()
		reply, err := transport.SendExpectingReply(context.Background(), addr, m, 4096, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if reply == nil {
			return nil
		}
		a, _, err := wire.OpenAck(cipher, *reply)
		if err != nil {
			t.Fatalf("an ack that does not open: %v", err)
		}
		return &a
	}

	a := ask(msg)
	if a == nil || a.Status != wire.AckApplied {
		t.Fatalf("first delivery: ack = %+v, want applied", a)
	}
	eventually(t, "the item to reach the clipboard", 10*time.Second, func() bool { return b.clip() == "hello via ack" })

	a = ask(msg) // the identical message again
	if a == nil || a.Status != wire.AckRejected || a.Code != wire.CodeReplay || a.Detail == "" {
		t.Fatalf("replayed delivery: ack = %+v, want a rejection with the replay code and a reason", a)
	}

	other, _ := clipcrypto.NewCipher("not the password")
	bad, _ := wire.SealItem(other, me, textClip("intruder"), wire.CopyNow())
	if a := ask(bad); a != nil {
		t.Fatalf("a message with the wrong password was acknowledged: %+v", a)
	}
	if strings.Contains(b.logs.String(), "intruder") {
		t.Fatal("content in the log")
	}
}

// SENDER side: a real daemon whose copy is refused by the peer used to see "sent" and say nothing. It now warns, with the
// peer's reason and what to do. A peer that predates acks (accepts and closes without replying) is NOT an error.
func TestADaemonWarnsWhenAPeerRejectsItsCopy(t *testing.T) {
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

	// A fake peer that rejects whatever it is sent, citing the clock; it records that it was reached.
	reached := make(chan struct{}, 8)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if _, err := protocol.ReadMessage(c, protocol.MaxPayloadSize); err == nil {
				reached <- struct{}{}
				nack, _ := wire.SealAck(cipher, clipcrypto.SenderID{5}, wire.Ack{
					Status: wire.AckRejected, Code: wire.CodeClockSkew, Detail: "message timestamp outside accepted window (check clocks on both machines)"})
				_ = protocol.WriteMessage(c, nack)
			}
			c.Close()
		}
	}()

	announce(t, cipher, udp, "rejecting-peer", ln.Addr().String())
	a.setClip(t, "a copy the peer will refuse")

	eventually(t, "the daemon to warn that the peer rejected its copy", 20*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "a peer rejected our copy")
	})
	var line string
	for _, l := range strings.Split(a.logs.String(), "\n") {
		if strings.Contains(l, "a peer rejected our copy") {
			line = l
		}
	}
	for _, want := range []string{"level=WARN", "clock mismatch", "check clocks", "NTP", "peer=127.0.0.1"} {
		if !strings.Contains(line, want) {
			t.Fatalf("the warning lacks %q: %s", want, line)
		}
	}
	if strings.Contains(a.logs.String(), "a copy the peer will refuse") {
		t.Fatal("clipboard content appeared in the log")
	}
	<-reached
}

// A peer that predates acks: it reads the message, closes without replying. That is a delivery, not a failure: no warning.
func TestAPeerThatNeverRepliesIsNotAnError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", tcp, udp, freeUDPPort(t))
	cipher, _ := clipcrypto.NewCipher(daemonPassword)

	got := make(chan struct{}, 8)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if _, err := protocol.ReadMessage(c, protocol.MaxPayloadSize); err == nil {
				got <- struct{}{}
			}
			c.Close()
		}
	}()

	announce(t, cipher, udp, "old-peer", ln.Addr().String())
	a.setClip(t, "delivered to an old peer")
	select {
	case <-got:
	case <-time.After(20 * time.Second):
		t.Fatalf("the old peer was never reached:\n%s", a.logs.String())
	}
	eventually(t, "the daemon to record the delivery", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "sent encrypted clipboard item")
	})
	for _, bad := range []string{"rejected our copy", "failed to send"} {
		if strings.Contains(a.logs.String(), bad) {
			t.Fatalf("an unacknowledged delivery was reported as a failure (%q):\n%s", bad, a.logs.String())
		}
	}
}

// A copy that peers keep REFUSING is attempted three times in all (each new peer appearance is a retry), then dropped with ONE
// warning carrying the reason; the next copy starts afresh. Ordered, not timed: the fourth peer, announced after the drop, must
// receive the NEXT copy as its first message, so the dropped one was never retried.
func TestACopyThatPeersKeepRejectingIsDroppedAfterThreeAttempts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", tcp, udp, freeUDPPort(t))
	cipher, _ := clipcrypto.NewCipher(daemonPassword)

	type peer struct {
		addr string
		got  chan string
	}
	startPeer := func(reject bool) *peer {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		p := &peer{addr: ln.Addr().String(), got: make(chan string, 16)}
		// Each peer has its OWN cipher (its own replay cache): the daemon sends one sealed message to every peer, and a
		// shared cache would let only the first peer to open it succeed.
		own, err := clipcrypto.NewCipher(daemonPassword)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				if msg, err := protocol.ReadMessage(c, protocol.MaxPayloadSize); err == nil {
					if it, _, _, err := wire.OpenItem(own, msg); err == nil {
						p.got <- string(it.Data)
					}
					ack := wire.Ack{Status: wire.AckApplied}
					if reject {
						ack = wire.Ack{Status: wire.AckRejected, Code: wire.CodeClockSkew, Detail: "message timestamp outside accepted window (check clocks on both machines)"}
					}
					if m, err := wire.SealAck(cipher, clipcrypto.SenderID{5}, ack); err == nil {
						_ = protocol.WriteMessage(c, m)
					}
				}
				c.Close()
			}
		}()
		return p
	}

	a.setClip(t, "the copy that will be refused")
	eventually(t, "the daemon to hold the copy", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "no peer is reachable yet")
	})

	p1, p2, p3 := startPeer(true), startPeer(true), startPeer(true)
	for i, p := range []*peer{p1, p2, p3} {
		announce(t, cipher, udp, fmt.Sprintf("rejecting-%d", i), p.addr)
		want := i + 1
		eventually(t, fmt.Sprintf("attempt %d to be refused", want), 15*time.Second, func() bool {
			return strings.Count(a.logs.String(), "a peer rejected our copy") >= want
		})
	}

	eventually(t, "the daemon to drop the copy", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "a copy was dropped: peers keep rejecting it")
	})
	if n := strings.Count(a.logs.String(), "a copy was dropped"); n != 1 {
		t.Fatalf("%d drop warnings, want 1", n)
	}
	var line string
	for _, l := range strings.Split(a.logs.String(), "\n") {
		if strings.Contains(l, "a copy was dropped") {
			line = l
		}
	}
	for _, want := range []string{"level=WARN", "attempts=3", "check clocks"} {
		if !strings.Contains(line, want) {
			t.Fatalf("the drop warning lacks %q: %s", want, line)
		}
	}

	// A fourth, ACCEPTING peer appears: the dropped copy must not be retried; the next copy is its first message.
	p4 := startPeer(false)
	announce(t, cipher, udp, "accepting", p4.addr)
	a.setClip(t, "the next copy")
	select {
	case first := <-p4.got:
		if first != "the next copy" {
			t.Fatalf("the accepting peer's first message was %q: the dropped copy was retried", first)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the next copy never reached the accepting peer:\n%s", a.logs.String())
	}
}

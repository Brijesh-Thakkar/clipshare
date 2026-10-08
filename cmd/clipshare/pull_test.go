package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

var cheapParams = clipcrypto.Params{Time: 1, MemoryKiB: 64, Threads: 1}

func testCipher(t *testing.T, pw string) *clipcrypto.Cipher {
	t.Helper()
	c, err := clipcrypto.NewCipherWithParams(pw, cheapParams)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// serve starts a transport server that routes to svc.handle and returns the service with its port set.
func serve(t *testing.T, svc *pullService) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	srv := transport.NewServer("127.0.0.1:0")
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	svc.port = uint16(srv.Addr().(*net.TCPAddr).Port)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.ServeReply(ctx, func(r net.Addr, m protocol.Message, reply transport.Replier) {
			if !svc.handle(ctx, r, m, reply) {
				t.Errorf("unhandled message type %s", m.Header.Type)
			}
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return srv.Addr().String()
}

func newService(t *testing.T, pw string, label byte, threshold int64) *pullService {
	t.Helper()
	s := &pullService{
		cph:        testCipher(t, pw),
		self:       clipcrypto.SenderID{label},
		threshold:  threshold,
		maxContent: 1 << 20,
		snaps:      syncengine.NewSnapshots(time.Minute),
		serving:    make(chan struct{}, maxConcurrentFetchServes),
		request:    transport.Request,
	}
	s.puller = syncengine.NewPuller(syncengine.PullConfig{
		Settle: time.Hour,
		Fetch:  s.fetch,
		Newer:  func([8]byte, syncengine.Meta) bool { return true },
		Apply: func(context.Context, clipboard.Item, [8]byte, syncengine.Meta) (syncengine.Result, error) {
			return syncengine.Applied, nil
		},
	})
	t.Cleanup(s.puller.Stop)
	return s
}

func bigPNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSmallItemsGoInlineAndLargeOnesAreAnnounced(t *testing.T) {
	s := newService(t, "pw", 1, 100)
	s.port = 4000

	small, err := s.seal(clipboard.Item{Data: []byte("tiny"), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()})
	if err != nil || small.Header.Type != protocol.TypeClip {
		t.Fatalf("small: %v %v", small.Header.Type, err)
	}
	if s.snaps.Held() != 0 {
		t.Fatal("a snapshot was kept for an item sent inline")
	}

	large, err := s.seal(clipboard.Item{Data: []byte(strings.Repeat("x", 100)), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()})
	if err != nil || large.Header.Type != protocol.TypeRef {
		t.Fatalf("large: %v %v", large.Header.Type, err)
	}
	if s.snaps.Held() != 1 {
		t.Fatal("no snapshot kept for an announced item")
	}
	if bytes.Contains(large.Body, []byte("xxxxxxxx")) || len(large.Body) > 200 {
		t.Fatal("the announcement carries the content")
	}

	// Threshold 0 disables announcing altogether.
	s.threshold = 0
	if m, _ := s.seal(clipboard.Item{Data: bytes.Repeat([]byte("y"), 5000), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()}); m.Header.Type != protocol.TypeClip {
		t.Fatalf("threshold 0 still announced: %s", m.Header.Type)
	}
}

func TestAnnouncedItemIsFetchedAndVerified(t *testing.T) {
	sender := newService(t, "pw", 1, 10)
	addr := serve(t, sender)
	recv := newService(t, "pw", 2, 10)

	item := clipboard.Item{Data: bigPNG(t), Format: clipboard.FormatPNG}
	m, err := sender.seal(item, syncengine.Meta{CopiedAt: time.Now()})
	if err != nil || m.Header.Type != protocol.TypeRef {
		t.Fatal(err)
	}
	ref, _, err := wire.OpenRef(recv.cph, m)
	if err != nil {
		t.Fatal(err)
	}

	got, err := recv.fetch(context.Background(), syncengine.Announcement{Ref: ref, Addr: addr})
	if err != nil || !bytes.Equal(got.Data, item.Data) || got.Format != clipboard.FormatPNG {
		t.Fatalf("fetch: %v", err)
	}
}

func TestFetchForAReplacedItemIsAnsweredGone(t *testing.T) {
	sender := newService(t, "pw", 1, 10)
	addr := serve(t, sender)
	recv := newService(t, "pw", 2, 10)

	first, _ := sender.seal(clipboard.Item{Data: []byte("first item, announced"), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()})
	sender.seal(clipboard.Item{Data: []byte("second item, announced"), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()})

	ref, _, _ := wire.OpenRef(recv.cph, first)
	_, err := recv.fetch(context.Background(), syncengine.Announcement{Ref: ref, Addr: addr})
	if !errors.Is(err, syncengine.ErrGone) {
		t.Fatalf("err = %v, want ErrGone", err)
	}
}

// What a hostile or confused peer can do at each step is refused, and refusing is observable: the daemon
// logs "rejected incoming clipboard message" (checked in the e2e suite); here we check the effect.
func TestPullRejectionsHaveNoEffect(t *testing.T) {
	recv := newService(t, "pw", 2, 10)
	recv.maxContent = 1000
	addr := serve(t, recv)

	rejected := make(chan string, 8)
	recv.onReject = func(_ net.Addr, reason any) { rejected <- fmt.Sprint(reason) }

	announced := make(chan syncengine.PullEvent, 8)
	recv.puller = syncengine.NewPuller(syncengine.PullConfig{
		Settle: time.Hour,
		Fetch: func(context.Context, syncengine.Announcement) (clipboard.Item, error) {
			return clipboard.Item{}, errors.New("unexpected fetch")
		},
		Newer: func([8]byte, syncengine.Meta) bool { return true },
		Apply: func(context.Context, clipboard.Item, [8]byte, syncengine.Meta) (syncengine.Result, error) {
			return 0, nil
		},
		OnEvent: func(e syncengine.PullEvent) { announced <- e },
	})
	defer recv.puller.Stop()

	good := clipboard.Item{Data: []byte("0123456789"), Format: clipboard.FormatText}
	mk := func(c *clipcrypto.Cipher, mutate func(*wire.Ref)) protocol.Message {
		r, _ := wire.NewRef(good, wire.CopyNow(), wire.Token{1}, 9999)
		mutate(&r)
		m, err := wire.SealRef(c, clipcrypto.SenderID{7}, r)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	other := testCipher(t, "not the password")
	unsolicited, _ := wire.SealData(recv.cph, clipcrypto.SenderID{7}, wire.Token{1}, good)

	for name, m := range map[string]protocol.Message{
		"wrong password":     mk(other, func(*wire.Ref) {}),
		"announces too much": mk(recv.cph, func(r *wire.Ref) { r.Size = 1001 }),
		"unsolicited data":   unsolicited,
		"future copy time":   mk(recv.cph, func(r *wire.Ref) { r.Meta.CopiedAt = time.Now().Add(time.Hour) }),
	} {
		if err := transport.Send(context.Background(), addr, m); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Every refusal is reported, and a refusal returns before anything is scheduled, so once all four
	// have been seen none of them can still be about to announce. Waiting for events, not for time.
	for i := 0; i < 4; i++ {
		select {
		case <-rejected:
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 4 hostile messages were rejected", i)
		}
	}
	if len(announced) != 0 {
		t.Fatalf("a rejected message scheduled a fetch (%d events)", len(announced))
	}

	// The same path accepts a good announcement (so the rejections above were about the messages).
	if err := transport.Send(context.Background(), addr, mk(recv.cph, func(*wire.Ref) {})); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-announced:
		if e.Kind != syncengine.PullScheduled || e.Ann.Addr != net.JoinHostPort("127.0.0.1", "9999") {
			t.Fatalf("event = %v addr %s", e.Kind, e.Ann.Addr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the valid announcement never arrived")
	}
}

func TestFetchWithTheWrongPasswordGetsNoData(t *testing.T) {
	sender := newService(t, "pw", 1, 10)
	addr := serve(t, sender)
	sender.seal(clipboard.Item{Data: []byte("secret content here"), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()})

	var tok wire.Token
	// Even the right token (the attacker would have to have seen the ref) is useless without the key.
	req, _ := wire.SealFetch(testCipher(t, "attacker"), clipcrypto.SenderID{9}, tok)
	_, err := transport.Request(context.Background(), addr, req, 4096)
	if err == nil {
		t.Fatal("a fetch sealed with the wrong password was answered")
	}
}

func TestFetchServingIsBounded(t *testing.T) {
	sender := newService(t, "pw", 1, 10)
	addr := serve(t, sender)
	m, _ := sender.seal(clipboard.Item{Data: []byte("some announced content"), Format: clipboard.FormatText}, syncengine.Meta{CopiedAt: time.Now()})
	recv := newService(t, "pw", 2, 10)
	ref, _, _ := wire.OpenRef(recv.cph, m)

	for i := 0; i < maxConcurrentFetchServes; i++ {
		sender.serving <- struct{}{} // all slots busy
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := recv.fetch(ctx, syncengine.Announcement{Ref: ref, Addr: addr}); err == nil {
		t.Fatal("a fetch was answered while every serving slot was busy")
	}

	<-sender.serving // free one
	if _, err := recv.fetch(ctx, syncengine.Announcement{Ref: ref, Addr: addr}); err != nil {
		t.Fatalf("fetch after a slot was freed: %v", err)
	}
}

// A ref or fetch carrying this node's own sender label is its own message come back: refused and reported, never
// scheduled or answered.
func TestRefAndFetchWithTheNodesOwnLabelAreRefused(t *testing.T) {
	recv := newService(t, "pw", 2, 10) // its own label is {2}
	addr := serve(t, recv)

	rejected := make(chan string, 4)
	recv.onReject = func(_ net.Addr, reason any) { rejected <- fmt.Sprint(reason) }
	events := make(chan syncengine.PullEvent, 4)
	recv.puller = syncengine.NewPuller(syncengine.PullConfig{
		Settle: time.Hour,
		Fetch: func(context.Context, syncengine.Announcement) (clipboard.Item, error) {
			return clipboard.Item{}, errors.New("unexpected")
		},
		Newer: func([8]byte, syncengine.Meta) bool { return true },
		Apply: func(context.Context, clipboard.Item, [8]byte, syncengine.Meta) (syncengine.Result, error) {
			return 0, nil
		},
		OnEvent: func(e syncengine.PullEvent) { events <- e },
	})
	defer recv.puller.Stop()
	recv.snaps.Put(clipboard.Item{Data: []byte("some announced content"), Format: clipboard.FormatText})

	self := clipcrypto.SenderID{2}
	good := clipboard.Item{Data: []byte("0123456789"), Format: clipboard.FormatText}
	ref, _ := wire.NewRef(good, wire.CopyNow(), wire.Token{1}, 9999)
	refMsg, _ := wire.SealRef(recv.cph, self, ref)
	fetchMsg, _ := wire.SealFetch(recv.cph, self, wire.Token{1})

	if err := transport.Send(context.Background(), addr, refMsg); err != nil {
		t.Fatal(err)
	}
	if _, err := transport.Request(context.Background(), addr, fetchMsg, 4096); err == nil {
		t.Fatal("a fetch carrying the node's own label was answered")
	}

	for i := 0; i < 2; i++ {
		select {
		case why := <-rejected:
			if !strings.Contains(why, "own sender label") {
				t.Fatalf("rejected for the wrong reason: %s", why)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 2 self-delivered messages were reported", i)
		}
	}
	if len(events) != 0 {
		t.Fatal("a self-delivered ref scheduled a fetch")
	}
}

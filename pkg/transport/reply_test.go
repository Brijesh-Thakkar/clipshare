package transport

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

func replyServer(t *testing.T, h ReplyHandler) (string, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := NewServer("127.0.0.1:0")
	if err := s.Listen(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = s.ServeReply(ctx, h) }()
	t.Cleanup(func() { cancel(); <-done })
	return s.Addr().String(), cancel
}

func msg(typ protocol.MessageType, body []byte) protocol.Message {
	return protocol.Message{
		Header: protocol.Header{Version: protocol.Version, Type: typ, Format: protocol.FormatText, Length: uint32(len(body))},
		Body:   body,
	}
}

func TestRequestGetsTheReplyOnTheSameConnection(t *testing.T) {
	second := make(chan error, 1)
	addr, _ := replyServer(t, func(_ net.Addr, m protocol.Message, reply Replier) {
		if err := reply(msg(protocol.TypeData, append([]byte("re:"), m.Body...))); err != nil {
			t.Error(err)
		}
		second <- reply(msg(protocol.TypeData, nil))
	})

	got, err := Request(context.Background(), addr, msg(protocol.TypeFetch, []byte("ask")), 1024)
	if err != nil || got.Header.Type != protocol.TypeData || !bytes.Equal(got.Body, []byte("re:ask")) {
		t.Fatalf("reply = %+v, %v", got, err)
	}
	if err := <-second; err == nil {
		t.Error("a second reply was allowed")
	}
}

// The requester applies the same rule as a server: a declared length over the limit is refused before
// the body is read.
func TestRequestRefusesAnOversizeReply(t *testing.T) {
	addr, _ := replyServer(t, func(_ net.Addr, _ protocol.Message, reply Replier) {
		_ = reply(msg(protocol.TypeData, make([]byte, 4096)))
	})

	_, err := Request(context.Background(), addr, msg(protocol.TypeFetch, []byte("x")), 100)
	if !errors.Is(err, protocol.ErrPayloadTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// A peer that accepts the request and never answers must not hang the requester past its context.
func TestRequestStopsWhenTheContextIsCancelled(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	addr, _ := replyServer(t, func(_ net.Addr, _ protocol.Message, _ Replier) {
		close(arrived)
		<-release
	})
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() {
		_, err := Request(ctx, addr, msg(protocol.TypeFetch, []byte("x")), 100)
		res <- err
	}()

	<-arrived // the server has the request and is holding it: the requester is now blocked reading
	cancel()

	select {
	case err := <-res:
		if err == nil {
			t.Fatal("no error after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Request did not return after its context was cancelled")
	}
}

func TestRequestToNobodyFails(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	if _, err := Request(context.Background(), addr, msg(protocol.TypeFetch, nil), 100); err == nil {
		t.Fatal("expected a dial error")
	}
}

// The single-reply rule is checked with the requester's connection still open: if it were closed first,
// a second write could fail for the wrong reason and the rule would look enforced when it is not.
func TestOnlyOneReplyPerConnection(t *testing.T) {
	second := make(chan error, 1)
	addr, _ := replyServer(t, func(_ net.Addr, _ protocol.Message, reply Replier) {
		_ = reply(msg(protocol.TypeData, []byte("one")))
		second <- reply(msg(protocol.TypeData, []byte("two")))
	})

	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := protocol.WriteMessage(c, msg(protocol.TypeFetch, []byte("x"))); err != nil {
		t.Fatal(err)
	}
	if _, err := protocol.ReadMessage(c, 100); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err == nil {
		t.Fatal("a second reply was written")
	}
}

// SendExpectingReply: delivery failures are errors; a missing reply is not (an older receiver closes without one).
func TestSendExpectingReplyDistinguishesNoReplyFromFailure(t *testing.T) {
	ctx := context.Background()

	addr, _ := replyServer(t, func(_ net.Addr, _ protocol.Message, reply Replier) {
		_ = reply(msg(protocol.TypeAck, []byte("ok")))
	})
	got, err := SendExpectingReply(ctx, addr, msg(protocol.TypeClip, []byte("x")), 1024, 2*time.Second)
	if err != nil || got == nil || string(got.Body) != "ok" {
		t.Fatalf("reply = %v, %v", got, err)
	}

	// The receiver handles the message and closes without replying (a build that predates acks).
	silent, _ := replyServer(t, func(net.Addr, protocol.Message, Replier) {})
	start := time.Now()
	got, err = SendExpectingReply(ctx, silent, msg(protocol.TypeClip, []byte("x")), 1024, 5*time.Second)
	if err != nil || got != nil {
		t.Fatalf("no reply: got %v, %v (want nil, nil)", got, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("a closed connection took %s to be recognised as 'no reply'", time.Since(start))
	}

	// A receiver that never answers and never closes: bounded by the wait.
	release := make(chan struct{})
	hang, _ := replyServer(t, func(net.Addr, protocol.Message, Replier) { <-release })
	defer close(release)
	start = time.Now()
	got, err = SendExpectingReply(ctx, hang, msg(protocol.TypeClip, []byte("x")), 1024, 300*time.Millisecond)
	if err != nil || got != nil || time.Since(start) > 3*time.Second {
		t.Fatalf("hung receiver: %v %v after %s", got, err, time.Since(start))
	}

	// Nobody there: a real error.
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := l.Addr().String()
	l.Close()
	if _, err := SendExpectingReply(ctx, dead, msg(protocol.TypeClip, nil), 1024, time.Second); err == nil {
		t.Fatal("expected a dial error")
	}
}

package transport

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

func TestServerSendReceive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	received := make(chan protocol.Message, 1)
	serverErr := make(chan error, 1)

	server := NewServer("127.0.0.1:0")

	// Bind the listener synchronously.
	//
	// This guarantees that Addr() is immediately available and avoids
	// having the test race with ListenAndServe creating the listener.
	if err := server.Listen(); err != nil {
		t.Fatalf("Listen() failed: %v", err)
	}

	addr := server.Addr()
	if addr == nil {
		t.Fatal("server address is nil after Listen()")
	}

	go func() {
		err := server.Serve(ctx, func(remote net.Addr, m protocol.Message) {
			if remote == nil {
				t.Error("handler got no remote address")
			}
			received <- m
		})

		serverErr <- err
	}()

	body := []byte("clipshare-tcp-test")
	expected := protocol.Message{
		Header: protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: uint32(len(body))},
		Body:   body,
	}

	sendCtx, sendCancel := context.WithTimeout(
		context.Background(),
		2*time.Second,
	)
	defer sendCancel()

	if err := Send(sendCtx, addr.String(), expected); err != nil {
		t.Fatalf("Send() failed: %v", err)
	}

	select {
	case got := <-received:
		if got.Header != expected.Header {
			t.Fatalf("header mismatch: got %+v, want %+v", got.Header, expected.Header)
		}

		if !bytes.Equal(got.Body, expected.Body) {
			t.Fatalf("body mismatch: got %q, want %q", got.Body, expected.Body)
		}

	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for received clipboard item")
	}

	// Cancelling the context must cause Serve() to shut down.
	//
	// Serve() closes the listener when the context is cancelled,
	// which unblocks the Accept() call.
	cancel()

	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatalf(
				"Serve() returned unexpected error during shutdown: %v",
				err,
			)
		}

	case <-time.After(2 * time.Second):
		t.Fatal("Serve() did not shut down after context cancellation")
	}
}

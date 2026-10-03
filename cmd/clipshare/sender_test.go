package main

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
)

// fakeSeal stands in for wire.SealItem: it counts calls and produces a message whose
// body is recognisably "sealed" without needing a cipher.
type fakeSeal struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeSeal) seal(item clipboard.Item, _ syncengine.Meta) (protocol.Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return protocol.Message{}, f.err
	}
	body := append([]byte("enc:"), item.Data...)
	return protocol.Message{
		Header: protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText, Length: uint32(len(body))},
		Body:   body,
	}, nil
}

func TestSenderEncryptsOnceAndCountsSuccesses(t *testing.T) {
	enc := &fakeSeal{}
	var mu sync.Mutex
	got := map[string]string{}

	send := newSender(enc.seal, func(_ context.Context, addr string, it protocol.Message) error {
		mu.Lock()
		defer mu.Unlock()
		got[addr] = string(it.Body)
		if addr == "10.0.0.9:9090" {
			return errors.New("connection refused")
		}
		return nil
	})

	n := send(context.Background(),
		[]string{"10.0.0.2:9090", "10.0.0.3:9090", "10.0.0.9:9090"},
		clipboard.Item{Data: []byte("hi"), Format: clipboard.FormatText}, syncengine.Meta{})

	if n != 2 {
		t.Fatalf("delivered = %d, want 2 (one peer failed)", n)
	}
	if enc.calls != 1 {
		t.Fatalf("encrypted %d times, want once for all peers", enc.calls)
	}
	for addr, data := range got {
		if data != "enc:hi" {
			t.Fatalf("%s got %q: peers must receive the ciphertext, never plaintext", addr, data)
		}
	}
	if len(got) != 3 {
		t.Fatalf("attempted %d peers, want 3", len(got))
	}
}

func TestSenderReportsZeroWhenEncryptionFails(t *testing.T) {
	called := false
	send := newSender((&fakeSeal{err: errors.New("rng broke")}).seal,
		func(context.Context, string, protocol.Message) error { called = true; return nil })

	if n := send(context.Background(), []string{"10.0.0.2:9090"}, clipboard.Item{Data: []byte("x")}, syncengine.Meta{}); n != 0 {
		t.Fatalf("delivered = %d", n)
	}
	if called {
		t.Fatal("something was sent although encryption failed")
	}
}

func TestSenderWithNoPeersSendsNothing(t *testing.T) {
	enc := &fakeSeal{}
	send := newSender(enc.seal, func(context.Context, string, protocol.Message) error {
		t.Fatal("delivery attempted without peers")
		return nil
	})
	if n := send(context.Background(), nil, clipboard.Item{Data: []byte("x")}, syncengine.Meta{}); n != 0 {
		t.Fatalf("delivered = %d", n)
	}
	if enc.calls != 0 {
		t.Fatal("encrypted for nobody")
	}
}

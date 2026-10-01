package main

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
)

type fakeEnc struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeEnc) Encrypt(p []byte, _ clipcrypto.SenderID, _ string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]byte("enc:"), p...), nil
}

func TestSenderEncryptsOnceAndCountsSuccesses(t *testing.T) {
	enc := &fakeEnc{}
	var mu sync.Mutex
	got := map[string]string{}

	send := newSender(enc, clipcrypto.SenderID{}, func(_ context.Context, addr string, it clipboard.Item) error {
		mu.Lock()
		defer mu.Unlock()
		got[addr] = string(it.Data)
		if addr == "10.0.0.9:9090" {
			return errors.New("connection refused")
		}
		return nil
	})

	n := send(context.Background(),
		[]string{"10.0.0.2:9090", "10.0.0.3:9090", "10.0.0.9:9090"},
		clipboard.Item{Data: []byte("hi"), Format: clipboard.FormatText})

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
	send := newSender(&fakeEnc{err: errors.New("rng broke")}, clipcrypto.SenderID{},
		func(context.Context, string, clipboard.Item) error { called = true; return nil })

	if n := send(context.Background(), []string{"10.0.0.2:9090"}, clipboard.Item{Data: []byte("x")}); n != 0 {
		t.Fatalf("delivered = %d", n)
	}
	if called {
		t.Fatal("something was sent although encryption failed")
	}
}

func TestSenderWithNoPeersSendsNothing(t *testing.T) {
	enc := &fakeEnc{}
	send := newSender(enc, clipcrypto.SenderID{}, func(context.Context, string, clipboard.Item) error {
		t.Fatal("delivery attempted without peers")
		return nil
	})
	if n := send(context.Background(), nil, clipboard.Item{Data: []byte("x")}); n != 0 {
		t.Fatalf("delivered = %d", n)
	}
	if enc.calls != 0 {
		t.Fatal("encrypted for nobody")
	}
}

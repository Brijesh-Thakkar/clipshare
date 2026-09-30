package crypto

import (
	"bytes"
	"testing"
	"time"
)

var fuzzEpoch = time.Unix(1_800_000_000, 0)

func fuzzCipher(f *testing.F) *Cipher {
	c, err := NewCipherWithParams("fuzz-password", testParams,
		WithClock(func() time.Time { return fuzzEpoch }),
		WithReplayCacheSize(1<<20))
	if err != nil {
		f.Fatal(err)
	}
	return c
}

// FuzzDecrypt drives the receive path with arbitrary bytes and arbitrary
// claimed formats. It must never panic. Random input essentially never
// authenticates, so seeds include valid messages that the fuzzer mutates to
// reach header parsing, AAD construction and the replay check.
func FuzzDecrypt(f *testing.F) {
	c := fuzzCipher(f)
	for _, pt := range [][]byte{nil, []byte("hello"), bytes.Repeat([]byte("x"), 1000)} {
		m, err := c.Encrypt(pt, SenderID{1, 2, 3}, "text/plain;charset=utf-8")
		if err != nil {
			f.Fatal(err)
		}
		f.Add(m, "text/plain;charset=utf-8")
	}
	f.Add([]byte{}, "")
	f.Add([]byte{Version}, "x")
	f.Add(bytes.Repeat([]byte{Version}, 64), "image/png")

	f.Fuzz(func(t *testing.T, msg []byte, format string) {
		// A fresh receiver each time so replay state cannot mask parsing.
		rx := fuzzCipher(f)
		_, _, _ = rx.Decrypt(msg, format) // must not panic
	})
}

// FuzzRoundTrip is the positive property: whatever we encrypt, a peer with
// the same password decrypts to the identical plaintext, with the sender
// intact, and any wrong format fails.
func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte("hello"), "text/plain;charset=utf-8", byte(1))
	f.Add([]byte{}, "", byte(0))

	f.Fuzz(func(t *testing.T, plaintext []byte, format string, s byte) {
		tx, rx := fuzzCipher(f), fuzzCipher(f)
		sender := SenderID{s}

		msg, err := tx.Encrypt(plaintext, sender, format)
		if err != nil {
			return // e.g. format longer than 65535 bytes: refused, not panicked
		}
		got, gotSender, err := rx.Decrypt(msg, format)
		if err != nil {
			t.Fatalf("round trip failed: %v", err)
		}
		if !bytes.Equal(got, plaintext) || gotSender != sender {
			t.Fatal("round trip changed plaintext or sender")
		}
		if _, _, err := fuzzCipher(f).Decrypt(msg, format+"x"); err == nil {
			t.Fatal("accepted a different format")
		}
	})
}

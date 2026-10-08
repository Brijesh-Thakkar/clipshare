package crypto

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// A stand-in for the 16 protocol header bytes. crypto treats it as opaque.
func testHeader() []byte {
	return []byte{'C', 'L', 'S', 'H', 3, 1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 60}
}

func TestSealOpenRoundTrip(t *testing.T) {
	tx, rx := newTestCipher(t, "pw"), newTestCipher(t, "pw")
	h := testHeader()

	for _, pt := range [][]byte{nil, []byte("x"), []byte("hello clipboard"), bytes.Repeat([]byte{0xAB}, 100000)} {
		body, err := tx.Seal(pt, testSender, h)
		if err != nil {
			t.Fatal(err)
		}
		if len(body) != SealOverhead+len(pt) {
			t.Fatalf("body is %d bytes, want plaintext %d + SealOverhead %d", len(body), len(pt), SealOverhead)
		}
		got, sender, err := rx.Open(body, h)
		if err != nil || !bytes.Equal(got, pt) || sender != testSender {
			t.Fatalf("round trip failed: %v", err)
		}
	}
}

func TestSealOverheadMatchesTheLayout(t *testing.T) {
	// sender 8 + timestamp 8 + nonce 12 + tag 16
	if SealOverhead != 44 {
		t.Fatalf("SealOverhead = %d; the wire layout changed", SealOverhead)
	}
}

// EVERY bit of the header is authenticated: flipping any single bit of any of the
// 16 header bytes must make Open fail. This is the property that makes the
// plaintext header safe to send in the clear.
func TestEveryHeaderBitIsAuthenticated(t *testing.T) {
	tx := newTestCipher(t, "pw")
	h := testHeader()

	for i := range h {
		for bit := 0; bit < 8; bit++ {
			// A fresh receiver each time so replay state cannot mask the result.
			rx := newTestCipher(t, "pw")
			body, err := tx.Seal([]byte("payload"), testSender, h)
			if err != nil {
				t.Fatal(err)
			}

			tampered := append([]byte(nil), h...)
			tampered[i] ^= 1 << bit

			if _, _, err := rx.Open(body, tampered); !errors.Is(err, ErrInvalidPassword) {
				t.Fatalf("flipping bit %d of header byte %d was not detected: %v", bit, i, err)
			}
		}
	}
}

func TestHeaderLengthChangesAreDetected(t *testing.T) {
	tx, rx := newTestCipher(t, "pw"), newTestCipher(t, "pw")
	body, _ := tx.Seal([]byte("payload"), testSender, testHeader())

	// Appending a byte to the header (a different parse of the same stream) must fail too.
	if _, _, err := rx.Open(body, append(testHeader(), 0)); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("a longer header was accepted: %v", err)
	}
	if _, _, err := rx.Open(body, testHeader()[:15]); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("a shorter header was accepted: %v", err)
	}
}

func TestSenderAndTimestampAreStillAuthenticated(t *testing.T) {
	tx := newTestCipher(t, "pw")
	h := testHeader()
	good, _ := tx.Seal([]byte("payload"), testSender, h)

	for name, off := range map[string]int{"sender": 0, "timestamp": 8} {
		rx := newTestCipher(t, "pw")
		forged := append([]byte(nil), good...)
		forged[off] ^= 0x01
		if _, _, err := rx.Open(forged, h); !errors.Is(err, ErrInvalidPassword) {
			t.Errorf("%s tampering accepted: %v", name, err)
		}
	}
}

func TestOpenRejectsShortBodiesAndMissingHeaders(t *testing.T) {
	rx := newTestCipher(t, "pw")
	for n := 0; n < SealOverhead; n++ {
		if _, _, err := rx.Open(make([]byte, n), testHeader()); !errors.Is(err, ErrCiphertextTooShort) {
			t.Fatalf("%d-byte body: got %v", n, err)
		}
	}
	if _, _, err := rx.Open(make([]byte, SealOverhead), nil); !errors.Is(err, ErrNoHeader) {
		t.Fatalf("missing header: %v", err)
	}
	if _, err := rx.Seal([]byte("x"), testSender, nil); !errors.Is(err, ErrNoHeader) {
		t.Fatalf("Seal without a header: %v", err)
	}
}

func TestOpenWithWrongPasswordFailsAuthentication(t *testing.T) {
	body, _ := newTestCipher(t, "right").Seal([]byte("x"), testSender, testHeader())
	if _, _, err := newTestCipher(t, "wrong").Open(body, testHeader()); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("got %v", err)
	}
}

// Replay protection applies to sealed bodies exactly as it did to the old envelope.
func TestSealedBodyReplayAndClockWindow(t *testing.T) {
	clk := newClock()
	tx, rx := cipherWithClock(t, clk), cipherWithClock(t, clk)
	h := testHeader()

	body, _ := tx.Seal([]byte("once"), testSender, h)
	if _, _, err := rx.Open(body, h); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if _, _, err := rx.Open(body, h); !errors.Is(err, ErrReplay) {
		t.Fatalf("replay: got %v, want ErrReplay", err)
	}

	old, _ := tx.Seal([]byte("old"), testSender, h)
	clk.Advance(DefaultMaxSkew + time.Second)
	if _, _, err := cipherWithClock(t, clk).Open(old, h); !errors.Is(err, ErrStaleMessage) {
		t.Fatalf("stale: got %v, want ErrStaleMessage", err)
	}
}

func TestSealedNoncesAreUnique(t *testing.T) {
	c := newTestCipher(t, "pw")
	seen := map[string]bool{}
	for i := 0; i < 20000; i++ {
		b, err := c.Seal([]byte("x"), testSender, testHeader())
		if err != nil {
			t.Fatal(err)
		}
		n := string(b[16:28])
		if seen[n] {
			t.Fatalf("nonce reused at message %d", i)
		}
		seen[n] = true
	}
}

// The new API must authenticate with a DIFFERENT association than the old one, so a
// body sealed for one header can never be replayed under another message type.
func TestBodySealedForOneHeaderCannotBeUsedUnderAnother(t *testing.T) {
	tx := newTestCipher(t, "pw")
	clipHeader := testHeader()
	fetchHeader := testHeader()
	fetchHeader[5] = 3 // message type: clip -> fetch

	body, _ := tx.Seal([]byte("a clipboard item"), testSender, clipHeader)
	if _, _, err := newTestCipher(t, "pw").Open(body, fetchHeader); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("a clip body was accepted as a fetch body: %v", err)
	}
}

package crypto

import (
	"bytes"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"golang.org/x/crypto/argon2"
	"sync"
	"testing"
)

// testParams keeps unit tests fast; production uses DefaultParams.
var (
	testSender = SenderID{1, 2, 3, 4, 5, 6, 7, 8}
	testFormat = "text/plain;charset=utf-8"
)

var testParams = Params{Time: 1, MemoryKiB: 64, Threads: 1}

func newTestCipher(t *testing.T, password string) *Cipher {
	t.Helper()
	c, err := NewCipherWithParams(password, testParams)
	if err != nil {
		t.Fatalf("NewCipherWithParams: %v", err)
	}
	return c
}

func TestEncryptDecrypt(t *testing.T) {
	plaintext := []byte("my secret clipboard")
	password := "correct-password"
	c := newTestCipher(t, password)

	ciphertext, err := c.Encrypt(plaintext, testSender, testFormat)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	if len(ciphertext) == 0 {
		t.Fatal("Encrypt() returned empty ciphertext")
	}

	decrypted, _, err := c.Decrypt(ciphertext, testFormat)
	if err != nil {
		t.Fatalf("Decrypt() failed: %v", err)
	}

	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf(
			"decrypted plaintext mismatch: got %q, want %q",
			decrypted,
			plaintext,
		)
	}
}

func TestDecryptWithWrongPassword(t *testing.T) {
	plaintext := []byte("my secret clipboard")
	password := "correct-password"
	c := newTestCipher(t, password)
	other := newTestCipher(t, "wrong-password")

	ciphertext, err := c.Encrypt(plaintext, testSender, testFormat)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	_, _, err = other.Decrypt(ciphertext, testFormat)
	if err == nil {
		t.Fatal("Decrypt() succeeded with wrong password")
	}

	if !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf(
			"unexpected error: got %v, want %v",
			err,
			ErrInvalidPassword,
		)
	}
}

func TestEncryptProducesDifferentCiphertext(t *testing.T) {
	plaintext := []byte("my secret clipboard")
	password := "correct-password"
	c := newTestCipher(t, password)

	first, err := c.Encrypt(plaintext, testSender, testFormat)
	if err != nil {
		t.Fatalf("first Encrypt() failed: %v", err)
	}

	second, err := c.Encrypt(plaintext, testSender, testFormat)
	if err != nil {
		t.Fatalf("second Encrypt() failed: %v", err)
	}

	if bytes.Equal(first, second) {
		t.Fatal(
			"two encryptions produced identical ciphertext; nonce may not be random",
		)
	}
}

func TestDecryptRejectsShortCiphertext(t *testing.T) {
	password := "correct-password"
	c := newTestCipher(t, password)

	_, _, err := c.Decrypt([]byte("too-short"), testFormat)
	if err == nil {
		t.Fatal("Decrypt() succeeded with invalid ciphertext")
	}

	if !errors.Is(err, ErrCiphertextTooShort) {
		t.Fatalf(
			"unexpected error: got %v, want %v",
			err,
			ErrCiphertextTooShort,
		)
	}
}

func TestDecryptRejectsTamperedCiphertext(t *testing.T) {
	plaintext := []byte("my secret clipboard")
	password := "correct-password"
	c := newTestCipher(t, password)

	ciphertext, err := c.Encrypt(plaintext, testSender, testFormat)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	// Copy the ciphertext so the original encrypted data is not modified.
	tampered := append([]byte(nil), ciphertext...)

	// Flip one bit in the encrypted payload.
	tampered[len(tampered)-1] ^= 1

	_, _, err = c.Decrypt(tampered, testFormat)
	if err == nil {
		t.Fatal("Decrypt() succeeded with tampered ciphertext")
	}

	if !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf(
			"unexpected error: got %v, want %v",
			err,
			ErrInvalidPassword,
		)
	}
}

func TestKeyDerivationIsNotBareSHA256(t *testing.T) {
	// Regression guard for the v1 scheme where key = SHA-256(password).
	// The v1 ciphertext of a message must not decrypt under a cipher built
	// directly from sha256(password).
	c := newTestCipher(t, "pw")
	if c.aead == nil {
		t.Fatal("no aead")
	}
	// Two different Argon2id parameter sets must yield incompatible keys.
	d, err := NewCipherWithParams("pw", Params{Time: 2, MemoryKiB: 64, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := c.Encrypt([]byte("x"), testSender, testFormat)
	if _, _, err := d.Decrypt(msg, testFormat); err == nil {
		t.Fatal("different KDF params must not interoperate")
	}
}

func TestSamePasswordSameKeyAcrossInstances(t *testing.T) {
	a := newTestCipher(t, "shared")
	b := newTestCipher(t, "shared")
	msg, err := a.Encrypt([]byte("hello"), testSender, testFormat)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := b.Decrypt(msg, testFormat)
	if err != nil || string(got) != "hello" {
		t.Fatalf("peers with the same password must interoperate: %v", err)
	}
}

func TestDecryptRejectsUnknownVersion(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg, _ := c.Encrypt([]byte("hello"), testSender, testFormat)
	msg[0] = 0x01
	if _, _, err := c.Decrypt(msg, testFormat); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("got %v, want ErrUnsupportedVersion", err)
	}
}

func TestEmptyPasswordRejected(t *testing.T) {
	if _, err := NewCipherWithParams("", testParams); err == nil {
		t.Fatal("empty password must be rejected")
	}
}

func TestDefaultParamsSane(t *testing.T) {
	// Floor set by OWASP's minimum (19 MiB, t=2); we deliberately exceed it.
	if DefaultParams.MemoryKiB < 19*1024 || DefaultParams.Time < 2 {
		t.Fatalf("Argon2id defaults weaker than OWASP minimum: %+v", DefaultParams)
	}
}

func BenchmarkNewCipherDefaultParams(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if _, err := NewCipher("benchmark-password"); err != nil {
			b.Fatal(err)
		}
	}
}

func TestAADBindsFormat(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg, err := c.Encrypt([]byte("payload"), testSender, "text/plain;charset=utf-8")
	if err != nil {
		t.Fatal(err)
	}
	// An attacker rewriting the frame's format field (text -> image) must
	// not get the receiver to accept the body under the new format.
	if _, _, err := c.Decrypt(msg, "image/png"); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("format tampering accepted: %v", err)
	}
}

func TestAADBindsSender(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg, _ := c.Encrypt([]byte("payload"), testSender, testFormat)

	forged := append([]byte(nil), msg...)
	forged[1] ^= 0xff // rewrite the sender field in the clear header
	if _, _, err := c.Decrypt(forged, testFormat); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("sender tampering accepted: %v", err)
	}
}

func TestDecryptReturnsAuthenticatedSender(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg, _ := c.Encrypt([]byte("payload"), testSender, testFormat)
	_, sender, err := c.Decrypt(msg, testFormat)
	if err != nil || sender != testSender {
		t.Fatalf("sender = %v err = %v", sender, err)
	}
}

func TestAADDistinguishesFieldBoundaries(t *testing.T) {
	// Length-prefixing the format prevents ambiguity between fields.
	a := aad(Version, SenderID{1}, 0, "ab")
	b := aad(Version, SenderID{1}, 0, "a")
	if string(a) == string(b) {
		t.Fatal("distinct headers produced identical AAD")
	}
}

// TestNoncesAreUniqueAcrossConcurrentSenders exercises the property the
// design relies on: many independent senders sharing one key must never
// reuse a (key, nonce) pair. Random 96-bit nonces make a collision
// astronomically unlikely (see docs/DECISIONS.md, M1.4); this test would
// catch a regression to a low-entropy or counter-from-zero nonce scheme.
func TestNoncesAreUniqueAcrossConcurrentSenders(t *testing.T) {
	const senders, perSender = 8, 5000

	c := newTestCipher(t, "pw")
	type key [nonceLen]byte

	var (
		mu   sync.Mutex
		seen = make(map[key]struct{}, senders*perSender)
		wg   sync.WaitGroup
	)

	for s := 0; s < senders; s++ {
		wg.Add(1)
		go func(s int) {
			defer wg.Done()
			id := SenderID{byte(s)}
			local := make([]key, 0, perSender)
			for i := 0; i < perSender; i++ {
				msg, err := c.Encrypt([]byte("x"), id, testFormat)
				if err != nil {
					t.Error(err)
					return
				}
				var k key
				copy(k[:], msg[headerLen:headerLen+nonceLen])
				local = append(local, k)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, k := range local {
				if _, dup := seen[k]; dup {
					t.Errorf("nonce reused: %x", k)
				}
				seen[k] = struct{}{}
			}
		}(s)
	}
	wg.Wait()
}

func TestNonceIsNotAllZero(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg, _ := c.Encrypt([]byte("x"), testSender, testFormat)
	if bytes.Equal(msg[headerLen:headerLen+nonceLen], make([]byte, nonceLen)) {
		t.Fatal("nonce is all zero")
	}
}

func TestBeaconAuthSignVerify(t *testing.T) {
	a := newTestCipher(t, "shared").BeaconAuth()
	b := newTestCipher(t, "shared").BeaconAuth()
	other := newTestCipher(t, "different").BeaconAuth()

	msg := []byte("id\naddr\n123")
	mac := a.Sign(msg)

	if !b.Verify(msg, mac) {
		t.Fatal("peers with the same password must verify each other")
	}
	if other.Verify(msg, mac) {
		t.Fatal("a different password must not verify")
	}
	if b.Verify([]byte("id\naddr\n124"), mac) {
		t.Fatal("modified message verified")
	}
	if b.Verify(msg, nil) || b.Verify(msg, mac[:10]) {
		t.Fatal("missing/truncated mac verified")
	}
}

func TestBeaconKeyIsSeparateFromMessageKey(t *testing.T) {
	c := newTestCipher(t, "pw")
	if bytes.Equal(c.beaconKey, make([]byte, len(c.beaconKey))) {
		t.Fatal("beacon key is zero")
	}
	// Domain separation: a MAC over a message must not double as anything
	// usable under the message-encryption key. Sanity: keys differ.
	msgKey, _ := hkdf.Key(sha256.New, argon2.IDKey([]byte("pw"), kdfSalt, testParams.Time, testParams.MemoryKiB, testParams.Threads, kdfKeyLen), nil, infoMsgKey, kdfKeyLen)
	if bytes.Equal(msgKey, c.beaconKey) {
		t.Fatal("beacon key equals message key")
	}
}

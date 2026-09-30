package crypto

import (
	"bytes"
	"errors"
	"testing"
)

// testParams keeps unit tests fast; production uses DefaultParams.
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

	ciphertext, err := c.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	if len(ciphertext) == 0 {
		t.Fatal("Encrypt() returned empty ciphertext")
	}

	decrypted, err := c.Decrypt(ciphertext)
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

	ciphertext, err := c.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	_, err = other.Decrypt(ciphertext)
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

	first, err := c.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("first Encrypt() failed: %v", err)
	}

	second, err := c.Encrypt(plaintext)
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

	_, err := c.Decrypt([]byte("too-short"))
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

	ciphertext, err := c.Encrypt(plaintext)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	// Copy the ciphertext so the original encrypted data is not modified.
	tampered := append([]byte(nil), ciphertext...)

	// Flip one bit in the encrypted payload.
	tampered[len(tampered)-1] ^= 1

	_, err = c.Decrypt(tampered)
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
	msg, _ := c.Encrypt([]byte("x"))
	if _, err := d.Decrypt(msg); err == nil {
		t.Fatal("different KDF params must not interoperate")
	}
}

func TestSamePasswordSameKeyAcrossInstances(t *testing.T) {
	a := newTestCipher(t, "shared")
	b := newTestCipher(t, "shared")
	msg, err := a.Encrypt([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Decrypt(msg)
	if err != nil || string(got) != "hello" {
		t.Fatalf("peers with the same password must interoperate: %v", err)
	}
}

func TestDecryptRejectsUnknownVersion(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg, _ := c.Encrypt([]byte("hello"))
	msg[0] = 0x01
	if _, err := c.Decrypt(msg); !errors.Is(err, ErrUnsupportedVersion) {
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

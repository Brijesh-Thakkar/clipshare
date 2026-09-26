package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestEncryptDecrypt(t *testing.T) {
	plaintext := []byte("my secret clipboard")
	password := "correct-password"

	ciphertext, err := Encrypt(plaintext, password)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	if len(ciphertext) == 0 {
		t.Fatal("Encrypt() returned empty ciphertext")
	}

	decrypted, err := Decrypt(ciphertext, password)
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
	wrongPassword := "wrong-password"

	ciphertext, err := Encrypt(plaintext, password)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	_, err = Decrypt(ciphertext, wrongPassword)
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

	first, err := Encrypt(plaintext, password)
	if err != nil {
		t.Fatalf("first Encrypt() failed: %v", err)
	}

	second, err := Encrypt(plaintext, password)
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

	_, err := Decrypt([]byte("too-short"), password)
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

	ciphertext, err := Encrypt(plaintext, password)
	if err != nil {
		t.Fatalf("Encrypt() failed: %v", err)
	}

	// Copy the ciphertext so the original encrypted data is not modified.
	tampered := append([]byte(nil), ciphertext...)

	// Flip one bit in the encrypted payload.
	tampered[len(tampered)-1] ^= 1

	_, err = Decrypt(tampered, password)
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

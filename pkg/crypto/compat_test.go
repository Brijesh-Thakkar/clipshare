package crypto

// Test-only adapters. Before protocol v3 the tests called Encrypt(plaintext,
// sender, format) and Decrypt(msg, format). The production API is now
// Seal/Open with the real protocol header as associated data. These helpers
// keep the original tests (and their assertions) readable: the "format" string
// stands in for the header, via a deterministic 16-byte stand-in that differs
// whenever the format string differs, so "a different format fails
// authentication" still means what it says. crypto treats the header as opaque.

import (
	"crypto/hkdf"
	"crypto/sha256"

	"golang.org/x/crypto/argon2"
)

func standInHeader(format string) []byte {
	sum := sha256.Sum256([]byte("test-header|" + format))
	return sum[:16]
}

func (c *Cipher) Encrypt(plaintext []byte, sender SenderID, format string) ([]byte, error) {
	return c.Seal(plaintext, sender, standInHeader(format))
}

func (c *Cipher) Decrypt(body []byte, format string) ([]byte, SenderID, error) {
	return c.Open(body, standInHeader(format))
}

// Offsets inside a sealed body, for tests that tamper with specific fields.
const (
	offSender    = 0
	offTimestamp = len(SenderID{})
	offNonce     = len(SenderID{}) + 8
)

// masterFor and hkdfFor expose the two derivation steps so tests can play the part of another
// protocol version that shares the password and master key.
func masterFor(password string) []byte {
	return argon2.IDKey([]byte(password), kdfSalt, testParams.Time, testParams.MemoryKiB, testParams.Threads, kdfKeyLen)
}

func hkdfFor(master []byte, info string) ([]byte, error) {
	return hkdf.Key(sha256.New, master, nil, info, kdfKeyLen)
}

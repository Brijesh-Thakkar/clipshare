// Package crypto implements ClipShare's message encryption.
//
// Key hierarchy (derived ONCE at startup, never per message):
//
//	password --Argon2id(fixed app salt)--> master key (32 B)
//	master   --HKDF-SHA256(info=purpose)--> message key (32 B)
//
// Messages are sealed with AES-256-GCM. Only stdlib crypto/* and
// golang.org/x/crypto/argon2 are used; nothing here is a custom construction.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"golang.org/x/crypto/argon2"
)

// Version is the envelope version byte. v1 (no version byte, SHA-256 key)
// is intentionally NOT supported: it is cryptographically weak.
const Version byte = 0x02

var (
	ErrCiphertextTooShort = errors.New("ciphertext too short")
	ErrInvalidPassword    = errors.New("invalid password or corrupted message")
	ErrUnsupportedVersion = errors.New("unsupported message version (peer may be running an older, incompatible clipshare)")
)

// Params are the Argon2id cost parameters.
type Params struct {
	Time      uint32 // passes
	MemoryKiB uint32 // memory in KiB
	Threads   uint8  // parallelism
}

// DefaultParams follows RFC 9106 section 4 "second recommended option"
// (t=3, m=64 MiB, p=4). Measured on the dev machine (i5-13420H): ~43 ms
// per derivation, i.e. one guess costs an attacker ~43 ms and 64 MiB instead
// of the ~230 ns of the old SHA-256 scheme.
var DefaultParams = Params{Time: 3, MemoryKiB: 64 * 1024, Threads: 4}

// kdfSalt is a fixed, application-specific salt.
//
// Every peer must derive the same key from only the password, so the salt
// cannot be random per node. A fixed salt still provides domain separation
// but NOT per-user uniqueness: an attacker can precompute one guess table
// that works against every ClipShare user who picked the same password.
// Argon2id's cost bounds the damage (each table entry costs ~43 ms/64 MiB),
// but the real defence is a long random password. See docs/DECISIONS.md.
var kdfSalt = []byte("clipshare/v2/argon2id/psk-salt")

const (
	kdfKeyLen  = 32
	infoMsgKey = "clipshare v2 message key"
	nonceLen   = 12
)

// Cipher seals and opens messages. It is safe for concurrent use.
type Cipher struct {
	aead cipher.AEAD
}

// NewCipher derives keys from password with DefaultParams. It is expensive
// (tens of ms, 64 MiB): call it once at startup.
func NewCipher(password string) (*Cipher, error) {
	return NewCipherWithParams(password, DefaultParams)
}

// NewCipherWithParams is NewCipher with explicit Argon2id parameters
// (tests use cheap ones).
func NewCipherWithParams(password string, p Params) (*Cipher, error) {
	if password == "" {
		return nil, errors.New("password must not be empty")
	}
	if p.Time == 0 || p.MemoryKiB < 8 || p.Threads == 0 {
		return nil, errors.New("invalid argon2id parameters")
	}

	master := argon2.IDKey([]byte(password), kdfSalt, p.Time, p.MemoryKiB, p.Threads, kdfKeyLen)

	msgKey, err := hkdf.Key(sha256.New, master, nil, infoMsgKey, kdfKeyLen)
	if err != nil {
		return nil, fmt.Errorf("derive message key: %w", err)
	}

	block, err := aes.NewCipher(msgKey)
	if err != nil {
		return nil, fmt.Errorf("init aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}

	return &Cipher{aead: aead}, nil
}

// SenderID identifies the sending node inside an envelope.
//
// Under a pre-shared password this is a label, not an identity proof: any
// password holder can claim any SenderID. Binding it into the AAD only
// guarantees it cannot be altered independently of the ciphertext.
type SenderID [8]byte

const headerLen = 1 + len(SenderID{}) // version + sender

// aad builds the associated data: version || sender || len(format) || format.
// Everything the receiver trusts outside the ciphertext body is covered, so
// changing any of it makes the GCM tag check fail.
func aad(version byte, sender SenderID, format string) []byte {
	out := make([]byte, 0, headerLen+2+len(format))
	out = append(out, version)
	out = append(out, sender[:]...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(format)))
	return append(out, format...)
}

// Encrypt returns:
//
//	[ version (1) ][ sender (8) ][ nonce (12, random) ][ ciphertext ][ tag (16) ]
//
// format (the clipboard MIME type carried in the frame header) and sender
// are authenticated as associated data.
func (c *Cipher) Encrypt(plaintext []byte, sender SenderID, format string) ([]byte, error) {
	if len(format) > math.MaxUint16 {
		return nil, errors.New("format too long")
	}

	out := make([]byte, headerLen+nonceLen, headerLen+nonceLen+len(plaintext)+c.aead.Overhead())
	out[0] = Version
	copy(out[1:], sender[:])

	nonce := out[headerLen : headerLen+nonceLen]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	return c.aead.Seal(out, nonce, plaintext, aad(Version, sender, format)), nil
}

// Decrypt authenticates and decrypts a message produced by Encrypt.
// format must be the format the frame header claims; if it (or the sender,
// or the version) was altered in transit, authentication fails.
func (c *Cipher) Decrypt(msg []byte, format string) ([]byte, SenderID, error) {
	var sender SenderID

	if len(msg) < headerLen+nonceLen+c.aead.Overhead() {
		return nil, sender, ErrCiphertextTooShort
	}
	if msg[0] != Version {
		return nil, sender, ErrUnsupportedVersion
	}
	copy(sender[:], msg[1:headerLen])

	nonce := msg[headerLen : headerLen+nonceLen]
	plaintext, err := c.aead.Open(nil, nonce, msg[headerLen+nonceLen:], aad(msg[0], sender, format))
	if err != nil {
		return nil, SenderID{}, ErrInvalidPassword
	}
	return plaintext, sender, nil
}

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
	"time"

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
	kdfKeyLen     = 32
	infoMsgKey    = "clipshare v2 message key"
	infoBeaconKey = "clipshare v2 beacon auth key"
	nonceLen      = 12
)

// Cipher seals and opens messages. It is safe for concurrent use.
//
// Decrypt also enforces replay protection, so a Cipher used to receive
// carries state (the seen-message cache). Use one Cipher per process.
type Cipher struct {
	aead      cipher.AEAD
	beaconKey []byte
	now       func() time.Time
	replay    *replayGuard
}

// Option customises a Cipher.
type Option func(*options)

type options struct {
	now  func() time.Time
	skew time.Duration
	max  int
}

// WithClock overrides the clock (tests).
func WithClock(now func() time.Time) Option { return func(o *options) { o.now = now } }

// WithMaxSkew overrides the accepted clock difference between peers.
func WithMaxSkew(d time.Duration) Option { return func(o *options) { o.skew = d } }

// WithReplayCacheSize overrides the replay cache capacity.
func WithReplayCacheSize(n int) Option { return func(o *options) { o.max = n } }

// NewCipher derives keys from password with DefaultParams. It is expensive
// (tens of ms, 64 MiB): call it once at startup.
func NewCipher(password string, opts ...Option) (*Cipher, error) {
	return NewCipherWithParams(password, DefaultParams, opts...)
}

// NewCipherWithParams is NewCipher with explicit Argon2id parameters
// (tests use cheap ones).
func NewCipherWithParams(password string, p Params, opts ...Option) (*Cipher, error) {
	o := options{now: time.Now, skew: DefaultMaxSkew, max: DefaultReplayCacheSize}
	for _, opt := range opts {
		opt(&o)
	}
	if o.skew <= 0 || o.max <= 0 {
		return nil, errors.New("invalid replay protection settings")
	}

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

	beaconKey, err := hkdf.Key(sha256.New, master, nil, infoBeaconKey, kdfKeyLen)
	if err != nil {
		return nil, fmt.Errorf("derive beacon key: %w", err)
	}

	block, err := aes.NewCipher(msgKey)
	if err != nil {
		return nil, fmt.Errorf("init aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}

	return &Cipher{aead: aead, beaconKey: beaconKey, now: o.now, replay: newReplayGuard(o.skew, o.max)}, nil
}

// SenderID identifies the sending node inside an envelope.
//
// Under a pre-shared password this is a label, not an identity proof: any
// password holder can claim any SenderID. Binding it into the AAD only
// guarantees it cannot be altered independently of the ciphertext.
type SenderID [8]byte

// headerLen is version + sender + timestamp (unix ms, big endian).
const headerLen = 1 + len(SenderID{}) + 8

// aad builds the associated data: version || sender || timestamp || len(format) || format.
// Everything the receiver trusts outside the ciphertext body is covered, so
// changing any of it makes the GCM tag check fail.
func aad(version byte, sender SenderID, tsMillis uint64, format string) []byte {
	out := make([]byte, 0, headerLen+2+len(format))
	out = append(out, version)
	out = append(out, sender[:]...)
	out = binary.BigEndian.AppendUint64(out, tsMillis)
	out = binary.BigEndian.AppendUint16(out, uint16(len(format)))
	return append(out, format...)
}

// Encrypt returns:
//
//	[ version (1) ][ sender (8) ][ unix-ms timestamp (8) ][ nonce (12, random) ][ ciphertext ][ tag (16) ]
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
	ts := uint64(c.now().UnixMilli())
	binary.BigEndian.PutUint64(out[1+len(sender):], ts)

	nonce := out[headerLen : headerLen+nonceLen]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	return c.aead.Seal(out, nonce, plaintext, aad(Version, sender, ts, format)), nil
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
	copy(sender[:], msg[1:1+len(sender)])
	tsMillis := binary.BigEndian.Uint64(msg[1+len(sender) : headerLen])

	nonce := msg[headerLen : headerLen+nonceLen]
	plaintext, err := c.aead.Open(nil, nonce, msg[headerLen+nonceLen:], aad(msg[0], sender, tsMillis, format))
	if err != nil {
		return nil, SenderID{}, ErrInvalidPassword
	}

	// Replay checks run only AFTER authentication: the timestamp and nonce
	// are now known to come from a password holder, and unauthenticated
	// traffic cannot populate the cache.
	var key replayKey
	copy(key[:nonceLen], nonce)
	copy(key[nonceLen:], sender[:])
	if err := c.replay.accept(key, time.UnixMilli(int64(tsMillis)), c.now()); err != nil {
		return nil, SenderID{}, err
	}

	return plaintext, sender, nil
}

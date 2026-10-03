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
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"golang.org/x/crypto/argon2"
)

var (
	ErrCiphertextTooShort = errors.New("ciphertext too short")
	ErrInvalidPassword    = errors.New("invalid password or corrupted message")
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

// SenderID identifies the sending node inside a sealed body.
//
// Under a pre-shared password this is a label, not an identity proof: any
// password holder can claim any SenderID. It is bound into the associated data,
// so it cannot be altered independently of the ciphertext.
type SenderID [8]byte

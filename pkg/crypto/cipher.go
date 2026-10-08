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

// KeyVersion is the protocol version the derived keys belong to. It is part of EVERY
// HKDF label, so keys of different protocol versions are cryptographically independent
// even though they come from the same password and the same Argon2id master key.
//
// It must equal protocol.Version (a test in pkg/wire enforces that), and any future
// wire-format bump must bump it. Never reuse a label across versions: with a shared key,
// whether a message from one version can be accepted by another would depend on the two
// versions' associated-data layouts never colliding, a fragile argument that this makes
// unnecessary. See docs/DECISIONS.md ("HKDF labels are version-bound").
const KeyVersion = 3

// keyInfo builds the HKDF info string for a key purpose under a protocol version.
func keyInfo(purpose string, version int) string {
	return fmt.Sprintf("clipshare v%d %s", version, purpose)
}

const (
	kdfKeyLen = 32
	nonceLen  = 12

	purposeMessage = "message key"
	purposeBeacon  = "beacon auth key"

	// legacyKeyVersion is the last protocol version whose beacons we still need to
	// RECOGNISE (not accept). Its beacon key exists only to authenticate "an older peer is
	// on this network" reports; no legacy MESSAGE key is derived at all, so nothing a
	// pre-v3 peer sends can ever be opened.
	legacyKeyVersion = 2
)

// derivedKeys are the keys obtained from one Argon2id master key.
type derivedKeys struct {
	message      []byte // current version: encrypts and authenticates clipboard messages
	beacon       []byte // current version: signs discovery beacons
	legacyBeacon []byte // previous version: verifies (never signs) old-peer beacons, recognition only
}

// deriveKeys expands master into independent, purpose- and version-bound keys.
func deriveKeys(master []byte) (derivedKeys, error) {
	var k derivedKeys
	var err error

	if k.message, err = hkdf.Key(sha256.New, master, nil, keyInfo(purposeMessage, KeyVersion), kdfKeyLen); err != nil {
		return k, fmt.Errorf("derive message key: %w", err)
	}
	if k.beacon, err = hkdf.Key(sha256.New, master, nil, keyInfo(purposeBeacon, KeyVersion), kdfKeyLen); err != nil {
		return k, fmt.Errorf("derive beacon key: %w", err)
	}
	if k.legacyBeacon, err = hkdf.Key(sha256.New, master, nil, keyInfo(purposeBeacon, legacyKeyVersion), kdfKeyLen); err != nil {
		return k, fmt.Errorf("derive legacy beacon key: %w", err)
	}

	return k, nil
}

// Cipher seals and opens messages. It is safe for concurrent use.
//
// Decrypt also enforces replay protection, so a Cipher used to receive
// carries state (the seen-message cache). Use one Cipher per process.
type Cipher struct {
	aead            cipher.AEAD
	beaconKey       []byte
	legacyBeaconKey []byte
	now             func() time.Time
	replay          *replayGuard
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

	keys, err := deriveKeys(master)
	if err != nil {
		return nil, err
	}

	block, err := aes.NewCipher(keys.message)
	if err != nil {
		return nil, fmt.Errorf("init aes: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}

	return &Cipher{
		aead:            aead,
		beaconKey:       keys.beacon,
		legacyBeaconKey: keys.legacyBeacon,
		now:             o.now,
		replay:          newReplayGuard(o.skew, o.max),
	}, nil
}

// SenderID identifies the sending node inside a sealed body.
//
// Under a pre-shared password this is a label, not an identity proof: any
// password holder can claim any SenderID. It is bound into the associated data,
// so it cannot be altered independently of the ciphertext.
type SenderID [8]byte

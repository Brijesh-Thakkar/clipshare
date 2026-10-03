package crypto

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

// Sealed body layout (protocol version 3). The protocol header is NOT part of the
// body; it travels in the clear in front of it and is bound in as associated data.
//
//	[ sender (8) ][ unix-ms timestamp (8) ][ nonce (12, random) ][ ciphertext ][ tag (16) ]
//
// The associated data is the caller's header bytes followed by sender and
// timestamp. So the whole message, every header bit included, is authenticated:
// a change to the version, message type, flags, format or length in transit makes
// Open fail, exactly like a change to the ciphertext.
const (
	sealFixed = len(SenderID{}) + 8 + nonceLen

	// SealOverhead is how many bytes Seal adds to the plaintext (sender, timestamp,
	// nonce and the GCM tag). A caller building a header needs it to know the body
	// length in advance.
	SealOverhead = sealFixed + 16
)

var (
	// ErrNoHeader is returned when no header bytes are supplied: authenticating
	// nothing would silently disable header protection.
	ErrNoHeader = errors.New("a message header is required as associated data")
)

func sealAAD(header []byte, sender SenderID, tsMillis uint64) []byte {
	out := make([]byte, 0, len(header)+len(sender)+8)
	out = append(out, header...)
	out = append(out, sender[:]...)
	return binary.BigEndian.AppendUint64(out, tsMillis)
}

// Seal encrypts and authenticates plaintext, binding header (the exact protocol
// header bytes that will precede the body on the wire) and the sender and
// current time into the associated data.
func (c *Cipher) Seal(plaintext []byte, sender SenderID, header []byte) ([]byte, error) {
	if len(header) == 0 {
		return nil, ErrNoHeader
	}

	ts := uint64(c.now().UnixMilli())

	out := make([]byte, sealFixed, SealOverhead+len(plaintext))
	copy(out, sender[:])
	binary.BigEndian.PutUint64(out[len(sender):], ts)

	nonce := out[len(sender)+8 : sealFixed]
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}

	return c.aead.Seal(out, nonce, plaintext, sealAAD(header, sender, ts)), nil
}

// Open authenticates and decrypts a body produced by Seal. header must be the
// header bytes that were actually received with it. After authentication it
// applies replay protection (timestamp window and seen-message cache).
func (c *Cipher) Open(body, header []byte) ([]byte, SenderID, error) {
	var sender SenderID

	if len(header) == 0 {
		return nil, sender, ErrNoHeader
	}
	if len(body) < SealOverhead {
		return nil, sender, ErrCiphertextTooShort
	}

	copy(sender[:], body[:len(sender)])
	tsMillis := binary.BigEndian.Uint64(body[len(sender) : len(sender)+8])
	nonce := body[len(sender)+8 : sealFixed]

	plaintext, err := c.aead.Open(nil, nonce, body[sealFixed:], sealAAD(header, sender, tsMillis))
	if err != nil {
		return nil, SenderID{}, ErrInvalidPassword
	}

	// Replay checks run only AFTER authentication, so unauthenticated traffic
	// can never populate the cache or probe the clock window.
	var key replayKey
	copy(key[:nonceLen], nonce)
	copy(key[nonceLen:], sender[:])
	if err := c.replay.accept(key, time.UnixMilli(int64(tsMillis)), c.now()); err != nil {
		return nil, SenderID{}, err
	}

	return plaintext, sender, nil
}

package wire

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// Debounced pull. For a large item the sender announces it with a small Ref and sends the bytes only
// when the receiver asks (Fetch -> Data). This is NOT lazy transfer: the receiver asks after a short
// settle delay, not when the user pastes, so it only avoids transferring items that were replaced within
// moments. See docs/DECISIONS.md.

// Token names one announced item on its sender. It is random and unguessable, but it is not a secret
// that authenticates anything: every message is sealed with the shared key, and the data is verified
// against the hash in the Ref.
type Token [16]byte

var (
	// ErrBadRef: the ref plaintext is truncated or of an unknown shape.
	ErrBadRef = errors.New("malformed ref")

	// ErrGone: the sender answered that it no longer has the announced item (authenticated).
	ErrGone = errors.New("the sender no longer has the announced item")

	// ErrRefMismatch: delivered data is not what the ref announced (token, size or hash differ).
	ErrRefMismatch = errors.New("data does not match its ref")
)

// Ref announces an item the sender will serve on request.
type Ref struct {
	Meta   CopyMeta
	Format clipboard.Format
	Size   uint64   // content bytes
	Hash   [32]byte // SHA-256 of the content bytes
	Token  Token
	Port   uint16 // the sender's transport port; the host is the connection's source address
}

// NewRef describes item for an announcement: its size and SHA-256 are computed here, so a Ref cannot
// disagree with the item it announces.
func NewRef(item clipboard.Item, meta CopyMeta, token Token, port uint16) (Ref, error) {
	if _, err := FormatID(item.Format); err != nil {
		return Ref{}, err
	}
	return Ref{Meta: meta, Format: item.Format, Size: uint64(len(item.Data)), Hash: sha256.Sum256(item.Data), Token: token, Port: port}, nil
}

const refLen = metaLen + 8 + 32 + 16 + 2

func seal(c *crypto.Cipher, sender crypto.SenderID, t protocol.MessageType, f protocol.FormatID, plaintext []byte) (protocol.Message, error) {
	bodyLen := uint64(crypto.SealOverhead) + uint64(len(plaintext))
	if bodyLen > protocol.MaxPayloadSize {
		return protocol.Message{}, protocol.ErrPayloadTooLarge
	}
	h := protocol.Header{Version: protocol.Version, Type: t, Format: f, Length: uint32(bodyLen)}
	body, err := c.Seal(plaintext, sender, h.Bytes())
	if err != nil {
		return protocol.Message{}, err
	}
	return protocol.Message{Header: h, Body: body}, nil
}

func open(c *crypto.Cipher, m protocol.Message, want protocol.MessageType) ([]byte, crypto.SenderID, error) {
	if m.Header.Type != want {
		return nil, crypto.SenderID{}, fmt.Errorf("%w: %s", ErrUnexpectedType, m.Header.Type)
	}
	return c.Open(m.Body, m.Header.Bytes())
}

// SealRef builds the TypeRef message. The header's format id says what is announced.
func SealRef(c *crypto.Cipher, sender crypto.SenderID, r Ref) (protocol.Message, error) {
	id, err := FormatID(r.Format)
	if err != nil {
		return protocol.Message{}, err
	}
	p := make([]byte, 0, refLen)
	p = append(p, r.Meta.marshal()...)
	p = binary.BigEndian.AppendUint64(p, r.Size)
	p = append(p, r.Hash[:]...)
	p = append(p, r.Token[:]...)
	p = binary.BigEndian.AppendUint16(p, r.Port)
	return seal(c, sender, protocol.TypeRef, id, p)
}

// OpenRef authenticates a ref. The announced size is NOT checked against any limit here (the caller
// owns the limit); the copy time is bounded like a clip's.
func OpenRef(c *crypto.Cipher, m protocol.Message) (Ref, crypto.SenderID, error) {
	return openRefAt(c, m, time.Now())
}

func openRefAt(c *crypto.Cipher, m protocol.Message, now time.Time) (Ref, crypto.SenderID, error) {
	if m.Header.Type != protocol.TypeRef {
		return Ref{}, crypto.SenderID{}, fmt.Errorf("%w: %s", ErrUnexpectedType, m.Header.Type)
	}
	format, err := Format(m.Header.Format)
	if err != nil {
		return Ref{}, crypto.SenderID{}, err
	}
	p, sender, err := c.Open(m.Body, m.Header.Bytes())
	if err != nil {
		return Ref{}, crypto.SenderID{}, err
	}
	if len(p) != refLen || p[0] != metaVersion {
		return Ref{}, crypto.SenderID{}, ErrBadRef
	}
	r := Ref{
		Meta: CopyMeta{
			CopiedAt: time.UnixMilli(int64(binary.BigEndian.Uint64(p[1:9]))),
			Seq:      binary.BigEndian.Uint64(p[9:17]),
		},
		Format: format,
		Size:   binary.BigEndian.Uint64(p[17:25]),
		Port:   binary.BigEndian.Uint16(p[refLen-2:]),
	}
	copy(r.Hash[:], p[25:57])
	copy(r.Token[:], p[57:73])
	if r.Meta.CopiedAt.After(now.Add(MaxFutureSkew)) {
		return Ref{}, crypto.SenderID{}, fmt.Errorf("%w: %s ahead", ErrCopyTimeInFuture, r.Meta.CopiedAt.Sub(now).Round(time.Second))
	}
	return r, sender, nil
}

// SealFetch builds the request for the bytes behind token.
func SealFetch(c *crypto.Cipher, sender crypto.SenderID, token Token) (protocol.Message, error) {
	return seal(c, sender, protocol.TypeFetch, protocol.FormatNone, token[:])
}

// OpenFetch authenticates a fetch request and returns the token asked for.
func OpenFetch(c *crypto.Cipher, m protocol.Message) (Token, crypto.SenderID, error) {
	p, sender, err := open(c, m, protocol.TypeFetch)
	if err != nil {
		return Token{}, crypto.SenderID{}, err
	}
	var t Token
	if len(p) != len(t) {
		return Token{}, crypto.SenderID{}, ErrBadRef
	}
	copy(t[:], p)
	return t, sender, nil
}

// SealData builds the reply to a fetch: the token (so a reply cannot be taken for another item's)
// followed by the content.
func SealData(c *crypto.Cipher, sender crypto.SenderID, token Token, item clipboard.Item) (protocol.Message, error) {
	id, err := FormatID(item.Format)
	if err != nil {
		return protocol.Message{}, err
	}
	if err := clipboard.Validate(item); err != nil {
		return protocol.Message{}, err
	}
	p := make([]byte, 0, len(token)+len(item.Data))
	p = append(p, token[:]...)
	p = append(p, item.Data...)
	return seal(c, sender, protocol.TypeData, id, p)
}

// SealGone builds the reply to a fetch for an item the sender no longer holds: a data message with no
// format and only the token.
func SealGone(c *crypto.Cipher, sender crypto.SenderID, token Token) (protocol.Message, error) {
	return seal(c, sender, protocol.TypeData, protocol.FormatNone, token[:])
}

// OpenData authenticates a data reply and verifies it is exactly what ref announced: same token,
// format, size and SHA-256. Images are validated like any image from a peer.
func OpenData(c *crypto.Cipher, m protocol.Message, ref Ref) (clipboard.Item, error) {
	if m.Header.Type != protocol.TypeData {
		return clipboard.Item{}, fmt.Errorf("%w: %s", ErrUnexpectedType, m.Header.Type)
	}

	gone := m.Header.Format == protocol.FormatNone

	var format clipboard.Format
	if !gone {
		var err error
		if format, err = Format(m.Header.Format); err != nil {
			return clipboard.Item{}, err
		}
	}

	p, _, err := open(c, m, protocol.TypeData)
	if err != nil {
		return clipboard.Item{}, err
	}
	if len(p) < len(ref.Token) || !equalToken(p[:len(ref.Token)], ref.Token) {
		return clipboard.Item{}, fmt.Errorf("%w: token", ErrRefMismatch)
	}
	if gone {
		if len(p) != len(ref.Token) {
			return clipboard.Item{}, fmt.Errorf("%w: a gone reply carries content", ErrRefMismatch)
		}
		return clipboard.Item{}, ErrGone
	}
	data := p[len(ref.Token):]
	if format != ref.Format {
		return clipboard.Item{}, fmt.Errorf("%w: format", ErrRefMismatch)
	}
	if uint64(len(data)) != ref.Size {
		return clipboard.Item{}, fmt.Errorf("%w: size", ErrRefMismatch)
	}
	if sha256.Sum256(data) != ref.Hash {
		return clipboard.Item{}, fmt.Errorf("%w: hash", ErrRefMismatch)
	}
	item := clipboard.Item{Data: data, Format: format}
	if err := clipboard.Validate(item); err != nil {
		return clipboard.Item{}, err
	}
	return item, nil
}

func equalToken(b []byte, t Token) bool {
	var x byte
	for i := range t {
		x |= b[i] ^ t[i]
	}
	return x == 0
}

// AckStatus says what the receiver did with a message.
type AckStatus uint8

const (
	AckApplied    AckStatus = 0 // written to the clipboard (or, for a ref, scheduled for fetching)
	AckSuperseded AckStatus = 1 // authentic, but the receiver already holds a newer copy: nothing wrong
	AckRejected   AckStatus = 2 // refused; Code and Detail say why
)

// AckCode classifies a rejection so the sender can word it and act on it.
type AckCode uint8

const (
	CodeNone        AckCode = 0
	CodeClockSkew   AckCode = 1 // the message timestamp is outside the receiver's window: a clock is off
	CodeReplay      AckCode = 2
	CodeTooLarge    AckCode = 3 // larger than the receiver's limit
	CodeUnsupported AckCode = 4 // a format or message type the receiver cannot handle
	CodeInvalid     AckCode = 5 // content invalid for its format, or malformed metadata
	CodeSelf        AckCode = 6 // the message carries the receiver's own sender label
	CodeOther       AckCode = 7
)

// MaxAckDetail bounds the human-readable detail an ack carries.
const MaxAckDetail = 200

// ErrBadAck: an ack with an unknown status or code, or no body.
var ErrBadAck = errors.New("malformed ack")

// Ack is the receiver's reply to a clip or ref. Detail is a short human-readable reason (never clipboard content).
type Ack struct {
	Status AckStatus
	Code   AckCode
	Detail string
}

// SealAck builds the TypeAck reply. Detail is truncated to MaxAckDetail bytes.
func SealAck(c *crypto.Cipher, sender crypto.SenderID, a Ack) (protocol.Message, error) {
	if len(a.Detail) > MaxAckDetail {
		a.Detail = a.Detail[:MaxAckDetail]
	}
	p := append([]byte{byte(a.Status), byte(a.Code)}, a.Detail...)
	return seal(c, sender, protocol.TypeAck, protocol.FormatNone, p)
}

// OpenAck authenticates an ack and decodes it.
func OpenAck(c *crypto.Cipher, m protocol.Message) (Ack, crypto.SenderID, error) {
	p, sender, err := open(c, m, protocol.TypeAck)
	if err != nil {
		return Ack{}, crypto.SenderID{}, err
	}
	if len(p) < 2 || AckStatus(p[0]) > AckRejected || AckCode(p[1]) > CodeOther || len(p)-2 > MaxAckDetail {
		return Ack{}, crypto.SenderID{}, ErrBadAck
	}
	return Ack{Status: AckStatus(p[0]), Code: AckCode(p[1]), Detail: string(p[2:])}, sender, nil
}

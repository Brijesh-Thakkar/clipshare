// Package wire turns clipboard items into protocol messages and back: it is the
// only place that knows how a clipboard.Item, the v3 header (pkg/protocol) and
// the sealed envelope (pkg/crypto) fit together.
//
// The sync engine and dispatcher never see any of this; they move clipboard.Items.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

var (
	// ErrUnexpectedType: a message of another type reached code expecting a clip.
	ErrUnexpectedType = errors.New("unexpected message type")

	// ErrUnsupportedFormat: the clipboard format has no wire id in this build.
	ErrUnsupportedFormat = errors.New("clipboard format cannot be carried by this build")
)

// FormatID maps a clipboard format to its wire id.
func FormatID(f clipboard.Format) (protocol.FormatID, error) {
	switch f {
	case clipboard.FormatText:
		return protocol.FormatText, nil
	case clipboard.FormatPNG:
		return protocol.FormatPNG, nil
	}
	return protocol.FormatNone, fmt.Errorf("%w: %q", ErrUnsupportedFormat, string(f))
}

// Format maps a wire id back to a clipboard format.
func Format(id protocol.FormatID) (clipboard.Format, error) {
	switch id {
	case protocol.FormatText:
		return clipboard.FormatText, nil
	case protocol.FormatPNG:
		return clipboard.FormatPNG, nil
	}
	return "", fmt.Errorf("%w: id %d", ErrUnsupportedFormat, uint16(id))
}

// CopyMeta says when and in what order a clipboard item was copied on the node that copied it. It
// travels INSIDE the sealed body, never in the plaintext header: it is not needed before decryption, and
// a plaintext copy time would leak to a passive observer when the user actually copies things, on top of
// the message type and format the header already shows.
//
// It exists for conflict resolution (simultaneous copies on two machines). The time is the node's wall
// clock, so resolution is only as good as clock agreement (the protocol already requires clocks within
// 60 s for replay protection); ties are broken by sender label, then by Seq, so every node picks the same
// winner for the same pair.
type CopyMeta struct {
	// CopiedAt is when the user copied the item (millisecond resolution on the wire).
	CopiedAt time.Time
	// Seq is a per-node counter of local copies, a final tie-breaker and a debugging aid. It restarts
	// from zero when the node restarts.
	Seq uint64
}

// CopyNow is a CopyMeta for a copy made right now. Tests and tools use it; the daemon passes the
// engine's metadata, so a held item keeps the time it was really copied.
func CopyNow() CopyMeta { return CopyMeta{CopiedAt: time.Now()} }

const (
	metaVersion = 1
	metaLen     = 1 + 8 + 8 // version, copy time (unix ms), sequence

	// MaxFutureSkew is how far ahead of the receiver's clock a copy time may be. Without a bound a
	// password holder could stamp an item with a copy time far in the future and win every conflict
	// forever, silently discarding all later genuine copies.
	MaxFutureSkew = 60 * time.Second
)

var (
	// ErrBadCopyMeta: the copy-metadata prefix is missing, truncated or of an unknown version.
	ErrBadCopyMeta = errors.New("malformed copy metadata")

	// ErrCopyTimeInFuture: the claimed copy time is further ahead than clock skew can explain.
	ErrCopyTimeInFuture = errors.New("copy time is in the future")
)

func (m CopyMeta) marshal() []byte {
	b := make([]byte, 0, metaLen)
	b = append(b, metaVersion)
	b = binary.BigEndian.AppendUint64(b, uint64(m.CopiedAt.UnixMilli()))
	return binary.BigEndian.AppendUint64(b, m.Seq)
}

// SealItem builds the TypeClip message for item: the sealed plaintext is the copy metadata followed by
// the content. The header is derived first, with the body length stated up front, and then bound into
// the sealed body. Images are validated before they are sent.
func SealItem(c *crypto.Cipher, sender crypto.SenderID, item clipboard.Item, meta CopyMeta) (protocol.Message, error) {
	id, err := FormatID(item.Format)
	if err != nil {
		return protocol.Message{}, err
	}

	if err := clipboard.Validate(item); err != nil {
		return protocol.Message{}, err
	}

	bodyLen := uint64(crypto.SealOverhead) + metaLen + uint64(len(item.Data))
	if bodyLen > protocol.MaxPayloadSize {
		return protocol.Message{}, protocol.ErrPayloadTooLarge
	}

	h := protocol.Header{
		Version: protocol.Version,
		Type:    protocol.TypeClip,
		Format:  id,
		Length:  uint32(bodyLen),
	}

	plaintext := make([]byte, 0, metaLen+len(item.Data))
	plaintext = append(plaintext, meta.marshal()...)
	plaintext = append(plaintext, item.Data...)

	body, err := c.Seal(plaintext, sender, h.Bytes())
	if err != nil {
		return protocol.Message{}, err
	}

	return protocol.Message{Header: h, Body: body}, nil
}

// OpenItem authenticates a TypeClip message (header and body together) and returns the clipboard item,
// the sender label and the copy metadata. Replay protection applies. The content is validated for its
// declared format (an image from a peer is decoded by whatever application the user pastes into), and a
// copy time further in the future than clock skew allows is refused.
func OpenItem(c *crypto.Cipher, m protocol.Message) (clipboard.Item, crypto.SenderID, CopyMeta, error) {
	return OpenItemAt(c, m, time.Now())
}

// OpenItemAt is OpenItem with an explicit "now" (tests).
func OpenItemAt(c *crypto.Cipher, m protocol.Message, now time.Time) (clipboard.Item, crypto.SenderID, CopyMeta, error) {
	var none CopyMeta

	if m.Header.Type != protocol.TypeClip {
		return clipboard.Item{}, crypto.SenderID{}, none, fmt.Errorf("%w: %s", ErrUnexpectedType, m.Header.Type)
	}

	format, err := Format(m.Header.Format)
	if err != nil {
		return clipboard.Item{}, crypto.SenderID{}, none, err
	}

	plaintext, sender, err := c.Open(m.Body, m.Header.Bytes())
	if err != nil {
		return clipboard.Item{}, crypto.SenderID{}, none, err
	}

	if len(plaintext) < metaLen || plaintext[0] != metaVersion {
		return clipboard.Item{}, crypto.SenderID{}, none, ErrBadCopyMeta
	}

	meta := CopyMeta{
		CopiedAt: time.UnixMilli(int64(binary.BigEndian.Uint64(plaintext[1:9]))),
		Seq:      binary.BigEndian.Uint64(plaintext[9:17]),
	}

	if meta.CopiedAt.After(now.Add(MaxFutureSkew)) {
		return clipboard.Item{}, crypto.SenderID{}, none, fmt.Errorf("%w: %s ahead", ErrCopyTimeInFuture, meta.CopiedAt.Sub(now).Round(time.Second))
	}

	item := clipboard.Item{Data: plaintext[metaLen:], Format: format}

	if err := clipboard.Validate(item); err != nil {
		return clipboard.Item{}, crypto.SenderID{}, none, err
	}

	return item, sender, meta, nil
}

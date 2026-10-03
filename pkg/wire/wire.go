// Package wire turns clipboard items into protocol messages and back: it is the
// only place that knows how a clipboard.Item, the v3 header (pkg/protocol) and
// the sealed envelope (pkg/crypto) fit together.
//
// The sync engine and dispatcher never see any of this; they move clipboard.Items.
package wire

import (
	"errors"
	"fmt"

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

// SealItem builds the TypeClip message for item: the header is derived first, with
// the body length stated up front, and then bound into the sealed body.
func SealItem(c *crypto.Cipher, sender crypto.SenderID, item clipboard.Item) (protocol.Message, error) {
	id, err := FormatID(item.Format)
	if err != nil {
		return protocol.Message{}, err
	}

	bodyLen := uint64(crypto.SealOverhead) + uint64(len(item.Data))
	if bodyLen > protocol.MaxPayloadSize {
		return protocol.Message{}, protocol.ErrPayloadTooLarge
	}

	h := protocol.Header{
		Version: protocol.Version,
		Type:    protocol.TypeClip,
		Format:  id,
		Length:  uint32(bodyLen),
	}

	body, err := c.Seal(item.Data, sender, h.Bytes())
	if err != nil {
		return protocol.Message{}, err
	}

	return protocol.Message{Header: h, Body: body}, nil
}

// OpenItem authenticates a TypeClip message (header and body together) and
// returns the clipboard item and the sender label. Replay protection applies.
func OpenItem(c *crypto.Cipher, m protocol.Message) (clipboard.Item, crypto.SenderID, error) {
	if m.Header.Type != protocol.TypeClip {
		return clipboard.Item{}, crypto.SenderID{}, fmt.Errorf("%w: %s", ErrUnexpectedType, m.Header.Type)
	}

	format, err := Format(m.Header.Format)
	if err != nil {
		return clipboard.Item{}, crypto.SenderID{}, err
	}

	data, sender, err := c.Open(m.Body, m.Header.Bytes())
	if err != nil {
		return clipboard.Item{}, crypto.SenderID{}, err
	}

	return clipboard.Item{Data: data, Format: format}, sender, nil
}

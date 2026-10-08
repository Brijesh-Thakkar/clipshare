package protocol

// ClipShare wire protocol, version 3: the message header.
//
// Every message on the wire is a fixed 16-byte plaintext header followed by
// Length body bytes. The full specification, including the reasoning behind
// each field, is docs/WIRE.md; the constants here are the source of truth for
// the numbers.
//
//	offset  size  field
//	0       4     magic     "CLSH" (0x43 0x4C 0x53 0x48)
//	4       1     version   3
//	5       1     type      message type (MessageType)
//	6       2     flags     big endian (see Flag*)
//	8       2     format    big endian (FormatID); 0 for messages that carry no clipboard format
//	10      2     reserved  must be zero
//	12      4     length    big endian; number of body bytes that follow the header
//
// INVARIANT FOR ALL FUTURE VERSIONS: the magic occupies offsets 0-3 and the
// version occupies offset 4, forever. That is what lets any build, however old
// or new, recognise a ClipShare message and report "unsupported version N"
// instead of misparsing the rest of the header.
//
// The header is sent in the clear because a receiver needs the length (to bound
// its allocation) and the type before it can decrypt anything. It is NOT
// unauthenticated: the exact 16 bytes are bound into the AEAD's associated
// data, so changing any bit of version, type, flags, format or length makes
// authentication fail.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// HeaderSize is the size of the fixed header.
	HeaderSize = 16

	// Version is the protocol version this build speaks and the only one it
	// accepts. Versions 1 and 2 (the pre-M3 frame format) are not compatible.
	Version uint8 = 3
)

// Magic identifies a ClipShare message ("CLSH").
var Magic = [4]byte{'C', 'L', 'S', 'H'}

// MessageType says what the body of a message is.
type MessageType uint8

const (
	// TypeInvalid (0) is never valid on the wire.
	TypeInvalid MessageType = 0

	// TypeClip carries a whole clipboard item inline (sealed in an envelope).
	TypeClip MessageType = 1

	// TypeRef announces a clipboard item whose bytes are NOT sent yet
	// (lazy transfer): size, content hash and a transfer token.
	TypeRef MessageType = 2

	// TypeFetch asks the sender of a Ref for the bytes behind a token.
	TypeFetch MessageType = 3

	// TypeData carries (a chunk of) the bytes requested by a Fetch.
	TypeData MessageType = 4

	// TypeAck is the receiver's reply to a clip or ref on the SAME connection: whether it applied, kept a newer copy, or
	// rejected the message and why. Sealed like everything else, so only a password holder can send one. A sender
	// that gets no reply (a receiver that predates acks closes the connection) treats the delivery as unacknowledged.
	TypeAck MessageType = 5

	// 0x06-0x0F are reserved for further clipboard-transfer messages.
	// 0x10-0x1F are reserved for pairing / key agreement (a future Noise
	// handshake). 0x20-0x7F are unassigned. 0x80-0xFF are reserved for
	// experiments and are never assigned.
)

func (t MessageType) String() string {
	switch t {
	case TypeClip:
		return "clip"
	case TypeRef:
		return "ref"
	case TypeFetch:
		return "fetch"
	case TypeData:
		return "data"
	case TypeAck:
		return "ack"
	}
	return fmt.Sprintf("type(%d)", uint8(t))
}

// Known reports whether t is a message type defined by this version.
func (t MessageType) Known() bool {
	return t >= TypeClip && t <= TypeAck
}

// FormatID identifies the clipboard format of the item a message concerns.
// It is a small registry rather than a MIME string: a fixed-width field cannot
// be made to overflow, cannot contain control characters and costs nothing to
// parse, and the MIME string for an id is fixed by this table.
type FormatID uint16

const (
	// FormatNone is used by messages that do not concern a clipboard format.
	FormatNone FormatID = 0

	// FormatText is text/plain;charset=utf-8.
	FormatText FormatID = 1

	// FormatPNG is image/png.
	FormatPNG FormatID = 2

	// FormatHTML is text/html. Reserved: defined so the id is never reused,
	// but not implemented, so a message using it is refused (ErrUnsupportedFormat).
	FormatHTML FormatID = 3

	// 0x0004-0x7FFF are unassigned. 0x8000-0xFFFF are reserved for
	// experiments and are never assigned.
)

// Defined reports whether f is an id defined by this version (implemented or reserved).
func (f FormatID) Defined() bool { return f <= FormatHTML }

// Implemented reports whether this build can carry f.
func (f FormatID) Implemented() bool { return f == FormatText || f == FormatPNG }

// Flag bits.
//
// A receiver MUST refuse any message with a flag set that it does not
// implement (fail closed); it never ignores bits it does not understand,
// because an ignored "compressed" or "different key" bit would make it
// misinterpret the body.
const (
	// FlagCompressed: the body (inside the envelope) is compressed. Reserved for M4;
	// version 3 refuses it.
	FlagCompressed uint16 = 1 << 0

	// FlagCompressionMask covers FlagCompressed and bits 1-3, reserved for a
	// compression algorithm id (M4).
	FlagCompressionMask uint16 = 0x000F

	// FlagStreamMask covers bits 4-7, reserved for stream/chunk semantics of
	// lazy transfers (e.g. "final chunk"); assigned when TypeData is built.
	FlagStreamMask uint16 = 0x00F0

	// FlagKeyModeMask covers bits 8-11: which key the body is sealed with.
	// 0 is the shared-password key. Non-zero values are reserved for session
	// keys from a future Noise-based pairing; version 3 refuses them.
	FlagKeyModeMask uint16 = 0x0F00
	KeyModePSK      uint16 = 0 << 8

	// Bits 12-15 are reserved.

	// SupportedFlags is the set of flag bits this build implements (none yet).
	SupportedFlags uint16 = 0
)

// Header is the decoded fixed header.
type Header struct {
	Version uint8
	Type    MessageType
	Flags   uint16
	Format  FormatID
	Length  uint32
}

// Message is a header and its body, exactly as carried on the wire.
type Message struct {
	Header Header
	Body   []byte
}

// Errors returned by header parsing and message framing. All of them are
// reported to the operator by the daemon (see transport.Limits.OnFrameError);
// none contains message content.
var (
	// ErrBadMagic: the first four bytes are not "CLSH": not a ClipShare peer
	// (or a corrupted stream).
	ErrBadMagic = errors.New("not a ClipShare message (bad magic)")

	// ErrLegacyFrame: the bytes look like the pre-v3 frame format, i.e. the
	// peer runs an older ClipShare that must be upgraded.
	ErrLegacyFrame = errors.New("peer is using the old pre-v3 ClipShare protocol; upgrade it so all peers match")

	// ErrUnsupportedVersion: a ClipShare message with a different protocol version.
	ErrUnsupportedVersion = errors.New("unsupported protocol version")

	ErrUnknownType       = errors.New("unknown message type")
	ErrUnsupportedFormat = errors.New("clipboard format is defined but not supported by this build")
	ErrUnsupportedFlags  = errors.New("message uses flags this build does not support")
	ErrReservedNonZero   = errors.New("reserved header field is not zero")
	ErrFormatRequired    = errors.New("message type requires a clipboard format")
	ErrTruncated         = errors.New("message truncated")

	// ErrPayloadTooLarge and ErrUnknownFormat (the format id is not in the registry)
	// are declared in protocol.go, shared with the legacy frame code until it is removed.
)

// VersionError is the detail behind ErrUnsupportedVersion.
type VersionError struct{ Got uint8 }

func (e *VersionError) Error() string {
	rel := "a different"
	switch {
	case e.Got > Version:
		rel = "a NEWER"
	case e.Got < Version:
		rel = "an OLDER"
	}
	return fmt.Sprintf("unsupported protocol version %d: peer speaks %s protocol than this build (version %d); upgrade so all peers match",
		e.Got, rel, Version)
}

func (e *VersionError) Unwrap() error { return ErrUnsupportedVersion }

// FlagsError is the detail behind ErrUnsupportedFlags.
type FlagsError struct{ Unsupported uint16 }

func (e *FlagsError) Error() string {
	return fmt.Sprintf("message uses unsupported flag bits 0x%04x", e.Unsupported)
}

func (e *FlagsError) Unwrap() error { return ErrUnsupportedFlags }

// Marshal encodes h. It does not validate; WriteMessage and ParseHeader do.
func (h Header) Marshal() [HeaderSize]byte {
	var b [HeaderSize]byte
	copy(b[0:4], Magic[:])
	b[4] = h.Version
	b[5] = byte(h.Type)
	binary.BigEndian.PutUint16(b[6:8], h.Flags)
	binary.BigEndian.PutUint16(b[8:10], uint16(h.Format))
	// b[10:12] reserved, zero
	binary.BigEndian.PutUint32(b[12:16], h.Length)
	return b
}

// Bytes returns the encoded header as a slice (used as AEAD associated data).
func (h Header) Bytes() []byte {
	b := h.Marshal()
	return b[:]
}

// ParseHeader decodes and validates a header. The checks run in an order that
// keeps errors meaningful: magic first (is this ClipShare at all?), then the
// version (is the rest of the layout the one we know?), and only then the fields
// whose meaning the version defines.
func ParseHeader(b [HeaderSize]byte) (Header, error) {
	if [4]byte(b[0:4]) != Magic {
		// A pre-v3 frame starts with a 4-byte big-endian length (at most 10 MiB,
		// so its first byte is 0) followed by the format byte 0x01.
		if b[0] == 0 && b[4] == 0x01 {
			return Header{}, ErrLegacyFrame
		}
		return Header{}, ErrBadMagic
	}

	if b[4] != Version {
		return Header{}, &VersionError{Got: b[4]}
	}

	h := Header{
		Version: b[4],
		Type:    MessageType(b[5]),
		Flags:   binary.BigEndian.Uint16(b[6:8]),
		Format:  FormatID(binary.BigEndian.Uint16(b[8:10])),
		Length:  binary.BigEndian.Uint32(b[12:16]),
	}

	if b[10] != 0 || b[11] != 0 {
		return Header{}, ErrReservedNonZero
	}

	if unsupported := h.Flags &^ SupportedFlags; unsupported != 0 {
		return Header{}, &FlagsError{Unsupported: unsupported}
	}

	if !h.Type.Known() {
		return Header{}, fmt.Errorf("%w: %d", ErrUnknownType, uint8(h.Type))
	}

	if !h.Format.Defined() {
		return Header{}, fmt.Errorf("%w: %d", ErrUnknownFormat, uint16(h.Format))
	}

	if h.Format != FormatNone && !h.Format.Implemented() {
		return Header{}, fmt.Errorf("%w: %d", ErrUnsupportedFormat, uint16(h.Format))
	}

	if h.Type == TypeClip && h.Format == FormatNone {
		return Header{}, ErrFormatRequired
	}

	return h, nil
}

// ReadMessage reads one message. The declared body length is checked against
// maxBody BEFORE any body byte is read or allocated, and the body buffer then
// grows only as bytes actually arrive.
func ReadMessage(r io.Reader, maxBody uint32) (Message, error) {
	if maxBody > MaxPayloadSize {
		maxBody = MaxPayloadSize
	}

	var raw [HeaderSize]byte
	if n, err := io.ReadFull(r, raw[:]); err != nil {
		if n == 0 && errors.Is(err, io.EOF) {
			return Message{}, fmt.Errorf("%w: connection closed before a header", ErrTruncated)
		}
		return Message{}, fmt.Errorf("%w: header: %v", ErrTruncated, err)
	}

	h, err := ParseHeader(raw)
	if err != nil {
		return Message{}, err
	}

	if h.Length > maxBody {
		return Message{}, ErrPayloadTooLarge
	}

	body, err := io.ReadAll(io.LimitReader(r, int64(h.Length)))
	if err != nil {
		return Message{}, fmt.Errorf("%w: body: %v", ErrTruncated, err)
	}
	if uint32(len(body)) != h.Length {
		return Message{}, fmt.Errorf("%w: body: got %d of %d bytes", ErrTruncated, len(body), h.Length)
	}

	return Message{Header: h, Body: body}, nil
}

// WriteMessage validates m (by round-tripping its header through ParseHeader,
// so this build can never emit a message it would itself refuse) and writes
// header and body in a single Write.
func WriteMessage(w io.Writer, m Message) error {
	if m.Header.Version == 0 {
		m.Header.Version = Version
	}

	if uint64(len(m.Body)) > MaxPayloadSize {
		return ErrPayloadTooLarge
	}
	if uint64(m.Header.Length) != uint64(len(m.Body)) {
		return fmt.Errorf("header length %d does not match body length %d", m.Header.Length, len(m.Body))
	}

	raw := m.Header.Marshal()
	if _, err := ParseHeader(raw); err != nil {
		return fmt.Errorf("refusing to send an invalid header: %w", err)
	}

	frame := make([]byte, 0, HeaderSize+len(m.Body))
	frame = append(frame, raw[:]...)
	frame = append(frame, m.Body...)

	n, err := w.Write(frame)
	if err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}

	return nil
}

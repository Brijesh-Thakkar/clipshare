package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

const (
	// MaxPayloadSize caps incoming frames to 10 MB to prevent
	// excessive memory allocation from malformed or malicious input.
	MaxPayloadSize = 10 * 1024 * 1024

	// Type flags for wire format serialization.
	TypeFormatText uint8 = 0x01
)

var (
	ErrPayloadTooLarge = errors.New("payload exceeds maximum allowed size")
	ErrUnknownFormat   = errors.New("unknown wire format type")
)

// ReadFrame reads exactly one framed clipboard message from r.
//
// Wire format:
//
//	[4-byte payload length][1-byte format][N-byte data]
//
// The length field represents the size of everything after the
// length field: format byte + clipboard data.
func ReadFrame(r io.Reader) (clipboard.Item, error) {
	return ReadFrameLimit(r, MaxPayloadSize)
}

// ReadFrameLimit is ReadFrame with a caller-chosen payload limit
// (which may not exceed MaxPayloadSize).
func ReadFrameLimit(r io.Reader, limit uint32) (clipboard.Item, error) {
	if limit > MaxPayloadSize {
		limit = MaxPayloadSize
	}

	// The first four bytes contain the payload length.
	var lengthBuffer [4]byte

	if _, err := io.ReadFull(r, lengthBuffer[:]); err != nil {
		return clipboard.Item{}, fmt.Errorf("read frame length: %w", err)
	}

	payloadLength := binary.BigEndian.Uint32(lengthBuffer[:])

	// The payload must contain at least the one-byte format field.
	if payloadLength < 1 {
		return clipboard.Item{}, io.ErrUnexpectedEOF
	}

	// Enforce the maximum frame size before allocating memory.
	if payloadLength > limit {
		return clipboard.Item{}, ErrPayloadTooLarge
	}

	// The first byte of the payload is the format type.
	var formatBuffer [1]byte

	if _, err := io.ReadFull(r, formatBuffer[:]); err != nil {
		return clipboard.Item{}, fmt.Errorf("read frame format: %w", err)
	}

	formatType := formatBuffer[0]

	// Decode the wire format type into our domain format.
	var format clipboard.Format

	switch formatType {
	case TypeFormatText:
		format = clipboard.FormatText

	default:
		return clipboard.Item{}, ErrUnknownFormat
	}

	// One byte of the payload was already consumed by the format field.
	dataLength := int64(payloadLength) - 1

	// Do NOT make([]byte, dataLength) here: the length is attacker-supplied,
	// and although it is bounded, pre-allocating it would let every idle
	// connection pin up to the limit in RAM. Reading through a LimitReader
	// grows the buffer only as bytes actually arrive.
	data, err := io.ReadAll(io.LimitReader(r, dataLength))
	if err != nil {
		return clipboard.Item{}, fmt.Errorf("read frame payload: %w", err)
	}
	if int64(len(data)) != dataLength {
		return clipboard.Item{}, fmt.Errorf("read frame payload: %w", io.ErrUnexpectedEOF)
	}

	return clipboard.Item{
		Data:   data,
		Format: format,
	}, nil
}

// WriteFrame encodes item into the ClipShare wire format
// and writes the complete frame to w.
func WriteFrame(w io.Writer, item clipboard.Item) error {
	// Convert the domain format into the wire format type.
	var formatType uint8

	switch item.Format {
	case clipboard.FormatText:
		formatType = TypeFormatText

	default:
		return ErrUnknownFormat
	}

	// The wire payload consists of:
	//
	//   1 byte format
	//   N bytes clipboard data
	//
	// Therefore the total payload length is:
	//
	//   1 + len(item.Data)
	payloadLength := uint64(1) + uint64(len(item.Data))

	// Enforce the maximum payload size.
	if payloadLength > MaxPayloadSize {
		return ErrPayloadTooLarge
	}

	// The wire protocol stores the payload length as uint32.
	if payloadLength > uint64(^uint32(0)) {
		return ErrPayloadTooLarge
	}

	// Allocate one buffer for the complete frame:
	//
	//   4 bytes -> payload length
	//   1 byte  -> format type
	//   N bytes -> clipboard data
	frame := make([]byte, 4+int(payloadLength))

	// Encode the payload length using network byte order.
	binary.BigEndian.PutUint32(
		frame[0:4],
		uint32(payloadLength),
	)

	// Store the format type immediately after the length header.
	frame[4] = formatType

	// Copy the clipboard data after the format byte.
	copy(frame[5:], item.Data)

	// Write the complete frame in one operation.
	n, err := w.Write(frame)
	if err != nil {
		return fmt.Errorf("write frame: %w", err)
	}

	// Guard against an invalid Writer that reports a short write
	// without returning an error.
	if n != len(frame) {
		return io.ErrShortWrite
	}

	return nil
}

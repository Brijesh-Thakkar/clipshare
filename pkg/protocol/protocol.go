// Package protocol defines ClipShare's wire format. See header.go for the v3
// message header and docs/WIRE.md for the specification.
package protocol

import "errors"

const (
	// MaxPayloadSize caps the body of one message to 10 MiB, bounding the memory a
	// hostile or malformed message can make a receiver allocate. (Lazy transfer,
	// which streams larger items in chunks, is built on top of this per-message cap.)
	MaxPayloadSize = 10 * 1024 * 1024
)

var (
	// ErrPayloadTooLarge: a declared or actual body length exceeds the limit.
	ErrPayloadTooLarge = errors.New("payload exceeds maximum allowed size")

	// ErrUnknownFormat: the format id is not in the registry.
	ErrUnknownFormat = errors.New("unknown clipboard format id")
)

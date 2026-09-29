package clipboard

import (
	"context"
	"errors"
)

// Sentinel errors for explicit domain-level error handling, we are not introducing OS level errors.
var (
	ErrUnavailable = errors.New("clipboard unavailable")
	ErrUnsupported = errors.New("unsupported clipboard format")
	ErrEmpty       = errors.New("clipboard is empty")
)

// above will be used by callers to handle errors in better way

// Format represents the MIME type of the clipboard content.
type Format string

const (
	FormatText Format = "text/plain;charset=utf-8"
)

// Item represents a raw clipboard payload with associated metadata.
type Item struct {
	Data   []byte
	Format Format
}

// Clipboard defines the contract for desktop clipboard abstractions.
type Clipboard interface {
	// Read retrieves the current clipboard payload matching the requested format.
	Read(ctx context.Context, format Format) (Item, error)

	// Write populates the desktop clipboard with the provided item.
	Write(ctx context.Context, item Item) error
}

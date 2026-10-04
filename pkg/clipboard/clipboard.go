package clipboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors for explicit domain-level error handling, we are not introducing OS level errors.
var (
	ErrUnavailable = errors.New("clipboard unavailable")
	ErrUnsupported = errors.New("unsupported clipboard format")
	ErrEmpty       = errors.New("clipboard is empty")

	// ErrTooLarge: the clipboard holds more data than the configured limit.
	ErrTooLarge = errors.New("clipboard content exceeds the size limit")

	// ErrInvalid: the content does not match its declared format (for example a "PNG"
	// that is not a PNG, or one declaring absurd dimensions).
	ErrInvalid = errors.New("clipboard content is not valid for its format")
)

// ErrNoSupportedFormat: the clipboard holds data, but none of it in a format this build can carry (an image offered
// only as BMP or JPEG, a list of files, ...). It is returned as a *NoSupportedFormatError naming what WAS offered, so the
// user can be told why their copy was not shared. An empty clipboard is ErrEmpty, not this.
var ErrNoSupportedFormat = errors.New("the clipboard holds no format ClipShare can sync")

// NoSupportedFormatError carries the formats the selection owner offered (type names only, never content).
type NoSupportedFormatError struct{ Offered []string }

func (e *NoSupportedFormatError) Error() string {
	return fmt.Sprintf("%v (offered: %s)", ErrNoSupportedFormat, strings.Join(e.Offered, ", "))
}

func (e *NoSupportedFormatError) Unwrap() error { return ErrNoSupportedFormat }

// above will be used by callers to handle errors in better way

// Format represents the MIME type of the clipboard content.
type Format string

const (
	// FormatText is plain UTF-8 text.
	FormatText Format = "text/plain;charset=utf-8"

	// FormatPNG is a PNG image.
	FormatPNG Format = "image/png"

	// FormatHTML is HTML / rich text. Reserved: defined so the name and the wire id are
	// never reused for something else, but no backend or peer implements it yet.
	FormatHTML Format = "text/html"
)

// Supported reports whether this build can read, write and transfer f.
func (f Format) Supported() bool {
	return f == FormatText || f == FormatPNG
}

// Item represents a raw clipboard payload with associated metadata.
type Item struct {
	Data   []byte
	Format Format
}

// Clipboard defines the contract for desktop clipboard abstractions. It is deliberately free of
// any backend vocabulary (no X11 atoms, targets, windows or Wayland objects), so a backend for
// another windowing system is a sibling package implementing the same interface.
type Clipboard interface {
	// Formats lists the formats currently on the clipboard that this backend can read, best
	// first according to the backend's own knowledge. It returns ErrEmpty if nothing readable is
	// there. It must be cheap: it never transfers the content.
	Formats(ctx context.Context) ([]Format, error)

	// Read retrieves the current clipboard payload matching the requested format.
	Read(ctx context.Context, format Format) (Item, error)

	// Write populates the desktop clipboard with the provided item.
	Write(ctx context.Context, item Item) error
}

// Change is an opaque token for one clipboard change, produced by backends that can report changes
// (see Notifier). Two events for different copies have different tokens even when the copied
// content is identical, which polling cannot see.
type Change struct {
	Token string
}

// Notifier is an OPTIONAL capability of a Clipboard backend: it reports clipboard changes made
// by something other than this process's own Write calls, so callers do not have to poll.
// A backend that cannot do this simply does not implement it.
type Notifier interface {
	// Changes returns a channel that receives one Change per foreign copy until ctx is done.
	// The channel is closed when the subscription ends (context cancelled or the connection
	// to the windowing system lost); callers must then fall back to polling.
	Changes(ctx context.Context) (<-chan Change, error)
}

package clipboard

import (
	"bytes"
	"fmt"
	"image/png"
)

// Limits for image content. Images arrive from other machines and are decoded by whatever
// application the user pastes into, so a hostile "image" is an attack on that application.
const (
	// MaxImagePixels bounds width*height (100 megapixels, e.g. 10000x10000).
	MaxImagePixels = 100_000_000

	// MaxImageDimension bounds either side.
	MaxImageDimension = 32768
)

// Validate checks that item.Data is plausibly what item.Format claims, WITHOUT decoding pixel data
// (so it cannot be made to allocate or burn CPU by a decompression bomb):
//   - text is accepted as is (applications put arbitrary bytes there);
//   - a PNG must have a valid signature and a well-formed IHDR whose declared dimensions are within limits.
//
// A PNG can be tiny on the wire and declare billions of pixels; rejecting by declared size is what stops a
// small message from crashing the viewer of the receiver.
func Validate(item Item) error {
	switch item.Format {
	case FormatText:
		return nil

	case FormatPNG:
		cfg, err := png.DecodeConfig(bytes.NewReader(item.Data))
		if err != nil {
			return fmt.Errorf("%w: png: %v", ErrInvalid, err)
		}

		if cfg.Width <= 0 || cfg.Height <= 0 ||
			cfg.Width > MaxImageDimension || cfg.Height > MaxImageDimension ||
			int64(cfg.Width)*int64(cfg.Height) > MaxImagePixels {
			return fmt.Errorf("%w: png dimensions %dx%d exceed the limits (%d per side, %d pixels)",
				ErrInvalid, cfg.Width, cfg.Height, MaxImageDimension, MaxImagePixels)
		}

		return nil

	default:
		return fmt.Errorf("%w: %q", ErrUnsupported, string(item.Format))
	}
}

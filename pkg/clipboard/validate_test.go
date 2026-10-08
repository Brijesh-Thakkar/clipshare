package clipboard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"testing"
)

func realPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	img.SetGray(0, 0, color.Gray{Y: 200})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pngClaiming builds a minimal PNG whose IHDR DECLARES w x h but contains no pixel data: what a
// decompression-bomb PNG looks like at the header level. Chunk CRCs are valid.
func pngClaiming(w, h uint32) []byte {
	chunk := func(typ string, data []byte) []byte {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		crc := crc32.ChecksumIEEE(append([]byte(typ), data...))
		_ = binary.Write(&b, binary.BigEndian, crc)
		return b.Bytes()
	}

	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8], ihdr[9] = 8, 0 // 8-bit grayscale

	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, chunk("IHDR", ihdr)...)
	out = append(out, chunk("IEND", nil)...)
	return out
}

func TestValidateAcceptsRealImagesAndText(t *testing.T) {
	for _, it := range []Item{
		{Data: realPNG(t, 1, 1), Format: FormatPNG},
		{Data: realPNG(t, 640, 480), Format: FormatPNG},
		{Data: []byte("hello"), Format: FormatText},
		{Data: []byte{0xff, 0xfe, 0x00}, Format: FormatText}, // not UTF-8: still accepted, apps do this
	} {
		if err := Validate(it); err != nil {
			t.Errorf("%s: %v", it.Format, err)
		}
	}
}

func TestValidateRejectsHostilePNGs(t *testing.T) {
	cases := map[string][]byte{
		"empty":                {},
		"not a png":            []byte("this is plainly not an image"),
		"signature only":       []byte("\x89PNG\r\n\x1a\n"),
		"truncated header":     realPNG(t, 4, 4)[:20],
		"wrong signature":      append([]byte("\x89PNX"), realPNG(t, 4, 4)[5:]...),
		"zero width":           pngClaiming(0, 10),
		"zero height":          pngClaiming(10, 0),
		"one side too long":    pngClaiming(MaxImageDimension+1, 1),
		"pixel bomb 50000^2":   pngClaiming(50000, 50000),
		"just over pixel cap":  pngClaiming(10001, 10001),
		"maximum uint32 sides": pngClaiming(0xFFFFFFFF, 0xFFFFFFFF),
	}
	for name, data := range cases {
		err := Validate(Item{Data: data, Format: FormatPNG})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}
}

func TestValidateBoundaryDimensionsAreAccepted(t *testing.T) {
	// Declared sizes at the limit are fine; one over is not (above).
	if err := Validate(Item{Data: pngClaiming(10000, 10000), Format: FormatPNG}); err != nil {
		t.Fatalf("10000x10000 (exactly the pixel cap) rejected: %v", err)
	}
	if err := Validate(Item{Data: pngClaiming(MaxImageDimension, 1), Format: FormatPNG}); err != nil {
		t.Fatalf("a maximum-width strip was rejected: %v", err)
	}
}

func TestValidateRejectsUnsupportedFormats(t *testing.T) {
	for _, f := range []Format{FormatHTML, "application/x-evil", ""} {
		if err := Validate(Item{Data: []byte("x"), Format: f}); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%q: got %v", f, err)
		}
	}
}

// The validator must not allocate for what the header merely CLAIMS.
func TestValidateDoesNotAllocateForClaimedSize(t *testing.T) {
	data := pngClaiming(10000, 10000) // claims 100 MP = hundreds of MB if decoded
	allocs := testing.AllocsPerRun(5, func() { _ = Validate(Item{Data: data, Format: FormatPNG}) })
	if allocs > 200 {
		t.Fatalf("%v allocations for a header-only check", allocs)
	}
}

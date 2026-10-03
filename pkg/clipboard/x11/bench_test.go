package x11

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/png"
	"math/rand"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// noisePNG returns a PNG of roughly targetBytes made of incompressible noise, the worst case
// for a screenshot-like payload (a real screenshot compresses better, so it would be smaller).
func noisePNG(b testing.TB, targetBytes int) []byte {
	b.Helper()
	side := 1
	for side*side < targetBytes {
		side++
	}
	img := image.NewGray(image.Rect(0, 0, side, side))
	rand.New(rand.NewSource(1)).Read(img.Pix)
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		b.Fatal(err)
	}
	return buf.Bytes()
}

// BenchmarkPollTick measures what the engine does on EVERY tick today (the cost of polling):
// ask which formats are present, read the content, hash it. It runs against a private Xvfb.
//
// These are measurements on one machine, not guarantees; docs/MEASUREMENTS.md records them
// with the hardware.
func BenchmarkPollTick(b *testing.B) {
	display := privateDisplay(b)
	c := &Clipboard{Display: display, MaxBytes: 64 << 20}

	cases := []struct {
		name string
		item clipboard.Item
	}{
		{"text_11B", clipboard.Item{Data: []byte("hello world"), Format: clipboard.FormatText}},
		{"png_1MiB", clipboard.Item{Data: noisePNG(b, 1<<20), Format: clipboard.FormatPNG}},
		{"png_8MiB", clipboard.Item{Data: noisePNG(b, 8<<20), Format: clipboard.FormatPNG}},
	}

	for _, tc := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if err := c.Write(ctx, tc.item); err != nil {
			cancel()
			b.Fatalf("%s: %v", tc.name, err)
		}

		b.Run(tc.name+"/formats_only", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := c.Formats(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})

		b.Run(tc.name+"/full_tick", func(b *testing.B) {
			b.SetBytes(int64(len(tc.item.Data)))
			for i := 0; i < b.N; i++ {
				formats, err := c.Formats(ctx)
				if err != nil {
					b.Fatal(err)
				}
				got, err := c.Read(ctx, formats[0])
				if err != nil {
					b.Fatal(err)
				}
				h := sha256.New()
				h.Write([]byte(got.Format))
				h.Write(got.Data)
				_ = h.Sum(nil)
			}
		})

		cancel()
	}
}

// BenchmarkHashOnly isolates the hashing part of a tick.
func BenchmarkHashOnly(b *testing.B) {
	for _, n := range []int{1 << 20, 8 << 20} {
		data := make([]byte, n)
		b.Run(fmt.Sprintf("sha256_%dMiB", n>>20), func(b *testing.B) {
			b.SetBytes(int64(n))
			for i := 0; i < b.N; i++ {
				_ = sha256.Sum256(data)
			}
		})
	}
}

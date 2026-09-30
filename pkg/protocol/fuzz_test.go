package protocol

import (
	"bytes"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// FuzzReadFrame feeds arbitrary bytes to the frame parser, which sits
// directly behind an unauthenticated network socket. Invariants: never
// panics, never returns more than the protocol ceiling, and anything it
// accepts re-encodes to exactly the bytes it consumed.
func FuzzReadFrame(f *testing.F) {
	for _, item := range []clipboard.Item{
		{Data: []byte("hello"), Format: clipboard.FormatText},
		{Data: nil, Format: clipboard.FormatText},
		{Data: bytes.Repeat([]byte{0xff}, 300), Format: clipboard.FormatText},
	} {
		var b bytes.Buffer
		if err := WriteFrame(&b, item); err != nil {
			f.Fatal(err)
		}
		f.Add(b.Bytes())
	}
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, 1})
	f.Add([]byte{0, 0, 0, 2, 0x7f, 0})

	f.Fuzz(func(t *testing.T, in []byte) {
		r := bytes.NewReader(in)
		item, err := ReadFrame(r)
		if err != nil {
			return
		}
		if len(item.Data) > MaxPayloadSize {
			t.Fatalf("returned %d bytes, above the ceiling", len(item.Data))
		}
		consumed := len(in) - r.Len()

		var out bytes.Buffer
		if err := WriteFrame(&out, item); err != nil {
			t.Fatalf("accepted frame cannot be re-encoded: %v", err)
		}
		if !bytes.Equal(out.Bytes(), in[:consumed]) {
			t.Fatalf("re-encoding differs from consumed input")
		}
	})
}

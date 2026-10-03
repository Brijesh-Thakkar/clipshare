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

// FuzzParseHeader: the v3 header parser sits behind an unauthenticated socket.
// Invariants: never panics; anything accepted re-encodes to exactly the input
// bytes (one canonical encoding) and satisfies every documented rule.
func FuzzParseHeader(f *testing.F) {
	f.Add(Header{Version: Version, Type: TypeClip, Format: FormatText, Length: 44}.Bytes())
	f.Add(Header{Version: Version, Type: TypeFetch, Length: 9}.Bytes())
	f.Add(make([]byte, HeaderSize))
	f.Add(append([]byte{'C', 'L', 'S', 'H', 2}, make([]byte, HeaderSize-5)...))
	f.Add(append([]byte{0, 0, 0, 5, 1}, make([]byte, HeaderSize-5)...))

	f.Fuzz(func(t *testing.T, in []byte) {
		if len(in) != HeaderSize {
			return // the parser takes exactly HeaderSize bytes
		}
		raw := [HeaderSize]byte(in)
		h, err := ParseHeader(raw)
		if err != nil {
			return
		}
		if h.Marshal() != raw {
			t.Fatalf("re-encoding differs: %x vs %x", h.Marshal(), raw)
		}
		if h.Version != Version || !h.Type.Known() || !h.Format.Defined() ||
			(h.Format != FormatNone && !h.Format.Implemented()) ||
			h.Flags&^SupportedFlags != 0 || (h.Type == TypeClip && h.Format == FormatNone) {
			t.Fatalf("accepted a header that breaks a documented rule: %+v", h)
		}
	})
}

// FuzzReadMessage: arbitrary byte streams. Invariants: never panics, the body
// never exceeds the limit, and an accepted message re-encodes to exactly the
// bytes consumed.
func FuzzReadMessage(f *testing.F) {
	var seed bytes.Buffer
	_ = WriteMessage(&seed, Message{Header: Header{Type: TypeClip, Format: FormatPNG, Length: 5}, Body: []byte("hello")})
	f.Add(seed.Bytes())
	f.Add([]byte{})
	f.Add([]byte("CLSH"))
	f.Add(append(Header{Version: Version, Type: TypeClip, Format: FormatText, Length: 1 << 20}.Bytes(), 'x'))

	f.Fuzz(func(t *testing.T, in []byte) {
		const limit = 1 << 16
		r := bytes.NewReader(in)
		m, err := ReadMessage(r, limit)
		if err != nil {
			return
		}
		if len(m.Body) > limit || uint32(len(m.Body)) != m.Header.Length {
			t.Fatalf("body %d bytes, header says %d, limit %d", len(m.Body), m.Header.Length, limit)
		}
		consumed := len(in) - r.Len()
		var out bytes.Buffer
		if err := WriteMessage(&out, m); err != nil {
			t.Fatalf("accepted message cannot be re-encoded: %v", err)
		}
		if !bytes.Equal(out.Bytes(), in[:consumed]) {
			t.Fatal("re-encoding differs from the consumed input")
		}
	})
}

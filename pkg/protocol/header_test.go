package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"runtime"
	"testing"
)

func validHeader() Header {
	return Header{Version: Version, Type: TypeClip, Format: FormatText, Length: 100}
}

func TestHeaderLayoutIsExactlyAsDocumented(t *testing.T) {
	// If this test needs changing, docs/WIRE.md and every other implementation must change too.
	got := Header{Version: 3, Type: TypeRef, Flags: 0, Format: FormatPNG, Length: 0x01020304}.Marshal()
	want := [HeaderSize]byte{
		'C', 'L', 'S', 'H', // magic
		3,    // version
		2,    // type = ref
		0, 0, // flags
		0, 2, // format = png
		0, 0, // reserved
		1, 2, 3, 4, // length
	}
	if got != want {
		t.Fatalf("layout changed:\n got %x\nwant %x", got, want)
	}
	if HeaderSize != 16 {
		t.Fatalf("HeaderSize = %d", HeaderSize)
	}
}

func TestParseHeaderRoundTrip(t *testing.T) {
	for _, h := range []Header{
		validHeader(),
		{Version: Version, Type: TypeClip, Format: FormatPNG, Length: 0},
		{Version: Version, Type: TypeFetch, Format: FormatNone, Length: 33},
		{Version: Version, Type: TypeData, Format: FormatPNG, Length: MaxPayloadSize},
		{Version: Version, Type: TypeRef, Format: FormatText, Length: 7},
	} {
		got, err := ParseHeader(h.Marshal())
		if err != nil || got != h {
			t.Errorf("round trip of %+v: got %+v err %v", h, got, err)
		}
	}
}

// Every refusal has its own error so the daemon can say WHY, and each is an
// observable event for tests and operators.
func TestParseHeaderRefusals(t *testing.T) {
	mut := func(f func(*[HeaderSize]byte)) [HeaderSize]byte {
		b := validHeader().Marshal()
		f(&b)
		return b
	}

	cases := []struct {
		name string
		raw  [HeaderSize]byte
		want error
	}{
		{"bad magic", mut(func(b *[HeaderSize]byte) { b[0] = 'X' }), ErrBadMagic},
		{"all zero", [HeaderSize]byte{}, ErrBadMagic},
		{"http", [HeaderSize]byte{'G', 'E', 'T', ' ', '/', ' ', 'H', 'T', 'T', 'P', '/', '1', '.', '1', '\r', '\n'}, ErrBadMagic},
		{"older version", mut(func(b *[HeaderSize]byte) { b[4] = 2 }), ErrUnsupportedVersion},
		{"version zero", mut(func(b *[HeaderSize]byte) { b[4] = 0 }), ErrUnsupportedVersion},
		{"newer version", mut(func(b *[HeaderSize]byte) { b[4] = 4 }), ErrUnsupportedVersion},
		{"far future version", mut(func(b *[HeaderSize]byte) { b[4] = 255 }), ErrUnsupportedVersion},
		{"type zero", mut(func(b *[HeaderSize]byte) { b[5] = 0 }), ErrUnknownType},
		{"unassigned type", mut(func(b *[HeaderSize]byte) { b[5] = 0x40 }), ErrUnknownType},
		{"pairing type reserved", mut(func(b *[HeaderSize]byte) { b[5] = 0x10 }), ErrUnknownType},
		{"compressed flag", mut(func(b *[HeaderSize]byte) { b[7] = 0x01 }), ErrUnsupportedFlags},
		{"key mode flag", mut(func(b *[HeaderSize]byte) { b[6] = 0x01 }), ErrUnsupportedFlags},
		{"every flag", mut(func(b *[HeaderSize]byte) { b[6], b[7] = 0xFF, 0xFF }), ErrUnsupportedFlags},
		{"undefined format", mut(func(b *[HeaderSize]byte) { b[9] = 0x77 }), ErrUnknownFormat},
		{"experimental format", mut(func(b *[HeaderSize]byte) { b[8] = 0x80 }), ErrUnknownFormat},
		{"html reserved but unsupported", mut(func(b *[HeaderSize]byte) { b[9] = byte(FormatHTML) }), ErrUnsupportedFormat},
		{"clip without a format", mut(func(b *[HeaderSize]byte) { b[8], b[9] = 0, 0 }), ErrFormatRequired},
		{"reserved byte 10", mut(func(b *[HeaderSize]byte) { b[10] = 1 }), ErrReservedNonZero},
		{"reserved byte 11", mut(func(b *[HeaderSize]byte) { b[11] = 1 }), ErrReservedNonZero},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseHeader(tc.raw); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// A pre-v3 frame ([u32 length][u8 format=1][data]) must be recognised as such,
// so an un-upgraded peer gets "upgrade", not a generic "bad magic".
func TestLegacyFrameIsRecognised(t *testing.T) {
	for _, length := range []uint32{1, 78, 4096, MaxPayloadSize} {
		var b [HeaderSize]byte
		binary.BigEndian.PutUint32(b[0:4], length)
		b[4] = 0x01
		if _, err := ParseHeader(b); !errors.Is(err, ErrLegacyFrame) {
			t.Errorf("length %d: got %v, want ErrLegacyFrame", length, err)
		}
	}
}

// The version check must come before any field whose meaning the version defines:
// a future layout may move or repurpose everything after offset 4.
func TestVersionIsCheckedBeforeOtherFields(t *testing.T) {
	b := validHeader().Marshal()
	b[4] = 9
	b[5] = 0xEE  // garbage type
	b[10] = 0xFF // garbage reserved
	b[6] = 0xFF  // garbage flags
	_, err := ParseHeader(b)
	var ve *VersionError
	if !errors.As(err, &ve) || ve.Got != 9 {
		t.Fatalf("got %v, want a VersionError for version 9", err)
	}
	if want := "NEWER"; !bytes.Contains([]byte(err.Error()), []byte(want)) {
		t.Fatalf("a newer peer should be described as newer: %v", err)
	}
	b[4] = 1
	if _, err := ParseHeader(b); err == nil || !bytes.Contains([]byte(err.Error()), []byte("OLDER")) {
		t.Fatalf("an older peer should be described as older: %v", err)
	}
}

// Parse and Marshal are inverses on every valid header: there is exactly one
// encoding of a header, so signing/AAD cannot be confused by a second spelling.
func TestEncodingIsCanonical(t *testing.T) {
	b := validHeader().Marshal()
	h, err := ParseHeader(b)
	if err != nil {
		t.Fatal(err)
	}
	if h.Marshal() != b {
		t.Fatal("re-encoding differs from the parsed bytes")
	}
}

func TestReadWriteMessageRoundTrip(t *testing.T) {
	body := []byte("opaque sealed body")
	m := Message{Header: Header{Type: TypeClip, Format: FormatText, Length: uint32(len(body))}, Body: body}

	var buf bytes.Buffer
	if err := WriteMessage(&buf, m); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != HeaderSize+len(body) {
		t.Fatalf("wrote %d bytes", buf.Len())
	}

	got, err := ReadMessage(&buf, MaxPayloadSize)
	if err != nil {
		t.Fatal(err)
	}
	if got.Header.Version != Version || got.Header.Type != TypeClip || !bytes.Equal(got.Body, body) {
		t.Fatalf("got %+v", got)
	}
}

func TestWriteMessageRefusesToSendWhatItWouldRefuse(t *testing.T) {
	var buf bytes.Buffer
	for name, m := range map[string]Message{
		"length mismatch":   {Header: Header{Type: TypeClip, Format: FormatText, Length: 5}, Body: []byte("abc")},
		"no format on clip": {Header: Header{Type: TypeClip, Length: 0}},
		"html":              {Header: Header{Type: TypeClip, Format: FormatHTML, Length: 0}},
		"compressed flag":   {Header: Header{Type: TypeClip, Format: FormatText, Flags: FlagCompressed}},
		"too large":         {Header: Header{Type: TypeClip, Format: FormatText, Length: MaxPayloadSize + 1}, Body: make([]byte, MaxPayloadSize+1)},
	} {
		buf.Reset()
		if err := WriteMessage(&buf, m); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if buf.Len() != 0 {
			t.Errorf("%s: wrote %d bytes before refusing", name, buf.Len())
		}
	}
}

func TestReadMessageTruncation(t *testing.T) {
	good := func() []byte {
		var b bytes.Buffer
		_ = WriteMessage(&b, Message{Header: Header{Type: TypeClip, Format: FormatText, Length: 10}, Body: make([]byte, 10)})
		return b.Bytes()
	}()

	for cut := 0; cut < len(good); cut++ {
		_, err := ReadMessage(bytes.NewReader(good[:cut]), MaxPayloadSize)
		if !errors.Is(err, ErrTruncated) {
			t.Fatalf("cut at %d: got %v, want ErrTruncated", cut, err)
		}
	}
}

func TestReadMessageLengthIsCheckedBeforeAllocating(t *testing.T) {
	h := Header{Version: Version, Type: TypeClip, Format: FormatText, Length: MaxPayloadSize}

	// Over the caller's limit: refused immediately, without reading any body.
	r := io.MultiReader(bytes.NewReader(h.Bytes()), bytes.NewReader([]byte("tiny")))
	if _, err := ReadMessage(r, 1000); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("got %v, want ErrPayloadTooLarge", err)
	}

	// Within the limit but never delivered: memory must follow the bytes received.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r = io.MultiReader(bytes.NewReader(h.Bytes()), bytes.NewReader([]byte("tiny")))
	_, err := ReadMessage(r, MaxPayloadSize)
	runtime.ReadMemStats(&after)

	if !errors.Is(err, ErrTruncated) {
		t.Fatalf("got %v, want ErrTruncated", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Fatalf("allocated %d bytes for a body that delivered 4", got)
	}
}

func TestReadMessageEmptyStreamIsATruncation(t *testing.T) {
	if _, err := ReadMessage(bytes.NewReader(nil), MaxPayloadSize); !errors.Is(err, ErrTruncated) {
		t.Fatalf("got %v", err)
	}
}

func TestFormatRegistryIsStable(t *testing.T) {
	// These numbers are on the wire forever.
	if FormatNone != 0 || FormatText != 1 || FormatPNG != 2 || FormatHTML != 3 {
		t.Fatal("format ids changed")
	}
	if TypeClip != 1 || TypeRef != 2 || TypeFetch != 3 || TypeData != 4 || TypeAck != 5 {
		t.Fatal("message type ids changed")
	}
	if !FormatText.Implemented() || !FormatPNG.Implemented() || FormatHTML.Implemented() || FormatNone.Implemented() {
		t.Fatal("implemented set changed")
	}
}

func TestEmptyBodyAndExactLimitBoundary(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteMessage(&buf, Message{Header: Header{Type: TypeClip, Format: FormatText}}); err != nil {
		t.Fatalf("empty body: %v", err)
	}
	m, err := ReadMessage(&buf, 0)
	if err != nil || len(m.Body) != 0 {
		t.Fatalf("empty body read: %v %+v", err, m)
	}

	body := make([]byte, 1000)
	buf.Reset()
	_ = WriteMessage(&buf, Message{Header: Header{Type: TypeClip, Format: FormatText, Length: 1000}, Body: body})
	raw := buf.Bytes()
	if _, err := ReadMessage(bytes.NewReader(raw), 1000); err != nil {
		t.Fatalf("a body exactly at the limit must be accepted: %v", err)
	}
	if _, err := ReadMessage(bytes.NewReader(raw), 999); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("one byte over the limit: got %v", err)
	}
}

// The documented example in docs/WIRE.md. If this fails, either the code or the spec
// changed; they must be changed together.
func TestWireSpecExampleVector(t *testing.T) {
	h := Header{Version: 3, Type: TypeClip, Flags: 0, Format: FormatText, Length: 60}
	const want = "434c534803010000000100000000003c"
	if got := hex.EncodeToString(h.Bytes()); got != want {
		t.Fatalf("header example in docs/WIRE.md is out of date:\n got %s\nwant %s", got, want)
	}

	parsed, err := ParseHeader(h.Marshal())
	if err != nil || parsed != h {
		t.Fatalf("example does not parse back: %v", err)
	}

	// 60 = 44 bytes of sealed-body overhead + a 16-byte clipboard item.
	if 60 != 44+16 {
		t.Fatal("arithmetic in the spec example changed")
	}
}

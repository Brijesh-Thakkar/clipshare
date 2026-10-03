package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

var cheap = crypto.Params{Time: 1, MemoryKiB: 64, Threads: 1}

func cipher(t *testing.T, pw string) *crypto.Cipher {
	t.Helper()
	c, err := crypto.NewCipherWithParams(pw, cheap)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

var sender = crypto.SenderID{1, 2, 3, 4, 5, 6, 7, 8}

func TestSealOpenItemRoundTrip(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")

	for _, item := range []clipboard.Item{
		{Data: []byte("hello"), Format: clipboard.FormatText},
		{Data: realPNG(t), Format: clipboard.FormatPNG},
		{Data: nil, Format: clipboard.FormatText},
	} {
		m, err := SealItem(tx, sender, item, CopyNow())
		if err != nil {
			t.Fatal(err)
		}
		if int(m.Header.Length) != len(m.Body) || m.Header.Type != protocol.TypeClip {
			t.Fatalf("header does not describe the body: %+v len(body)=%d", m.Header, len(m.Body))
		}

		got, from, _, err := OpenItem(rx, m)
		if err != nil || got.Format != item.Format || !bytes.Equal(got.Data, item.Data) || from != sender {
			t.Fatalf("round trip of %q failed: %v", item.Format, err)
		}
	}
}

// A message goes over a real byte stream, so test the whole path: seal, frame,
// parse, open.
func TestThroughTheCodec(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	m, _ := SealItem(tx, sender, clipboard.Item{Data: []byte("over the wire"), Format: clipboard.FormatText}, CopyNow())

	var buf bytes.Buffer
	if err := protocol.WriteMessage(&buf, m); err != nil {
		t.Fatal(err)
	}
	back, err := protocol.ReadMessage(&buf, protocol.MaxPayloadSize)
	if err != nil {
		t.Fatal(err)
	}
	got, _, _, err := OpenItem(rx, back)
	if err != nil || string(got.Data) != "over the wire" {
		t.Fatalf("%v %q", err, got.Data)
	}
}

// The reason for binding the header: a captured message cannot be re-labelled.
func TestRelabellingAMessageIsDetected(t *testing.T) {
	tx := cipher(t, "pw")
	orig, _ := SealItem(tx, sender, clipboard.Item{Data: []byte("a text clip"), Format: clipboard.FormatText}, CopyNow())

	relabel := map[string]func(*protocol.Message){
		"text -> png":   func(m *protocol.Message) { m.Header.Format = protocol.FormatPNG },
		"clip -> data":  func(m *protocol.Message) { m.Header.Type = protocol.TypeData },
		"clip -> fetch": func(m *protocol.Message) { m.Header.Type = protocol.TypeFetch; m.Header.Format = protocol.FormatNone },
		"length lies":   func(m *protocol.Message) { m.Header.Length-- },
	}
	for name, f := range relabel {
		m := orig
		f(&m)
		// Type changes are refused by OpenItem itself; format/length changes by authentication.
		_, _, _, err := OpenItem(cipher(t, "pw"), m)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// And specifically: the text/png relabel is caught by AUTHENTICATION, not by a type check.
	m := orig
	m.Header.Format = protocol.FormatPNG
	if _, _, _, err := OpenItem(cipher(t, "pw"), m); !errors.Is(err, crypto.ErrInvalidPassword) {
		t.Fatalf("format relabel: got %v, want an authentication failure", err)
	}
}

func TestOpenItemRefusesOtherMessageTypes(t *testing.T) {
	rx := cipher(t, "pw")
	m := protocol.Message{Header: protocol.Header{Version: protocol.Version, Type: protocol.TypeRef, Format: protocol.FormatText, Length: 0}}
	if _, _, _, err := OpenItem(rx, m); !errors.Is(err, ErrUnexpectedType) {
		t.Fatalf("got %v", err)
	}
}

func TestSealItemRefusesUnsupportedAndOversizedItems(t *testing.T) {
	tx := cipher(t, "pw")
	if _, err := SealItem(tx, sender, clipboard.Item{Data: []byte("<b>x</b>"), Format: clipboard.FormatHTML}, CopyNow()); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("html: got %v", err)
	}
	if _, err := SealItem(tx, sender, clipboard.Item{Data: []byte("x"), Format: "application/x-unknown"}, CopyNow()); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("unknown: got %v", err)
	}
	big := make([]byte, protocol.MaxPayloadSize)
	if _, err := SealItem(tx, sender, clipboard.Item{Data: big, Format: clipboard.FormatText}, CopyNow()); !errors.Is(err, protocol.ErrPayloadTooLarge) {
		t.Fatalf("oversized: got %v", err)
	}
}

func TestFormatMappingIsABijectionOverSupportedFormats(t *testing.T) {
	for _, f := range []clipboard.Format{clipboard.FormatText, clipboard.FormatPNG} {
		id, err := FormatID(f)
		if err != nil {
			t.Fatal(err)
		}
		if !id.Implemented() || !f.Supported() {
			t.Fatalf("%q: registries disagree about support", f)
		}
		back, err := Format(id)
		if err != nil || back != f {
			t.Fatalf("%q -> %d -> %q (%v)", f, id, back, err)
		}
	}
	if clipboard.FormatHTML.Supported() || protocol.FormatHTML.Implemented() {
		t.Fatal("html must stay unsupported until a backend implements it")
	}
}

func TestWrongPasswordIsRejected(t *testing.T) {
	m, _ := SealItem(cipher(t, "right"), sender, clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText}, CopyNow())
	if _, _, _, err := OpenItem(cipher(t, "wrong"), m); !errors.Is(err, crypto.ErrInvalidPassword) {
		t.Fatalf("got %v", err)
	}
}

// Key labels carry the protocol version. If the wire protocol is bumped and this is
// forgotten, two versions would share message keys; this fails the build instead.
func TestKeyVersionTracksTheProtocolVersion(t *testing.T) {
	if crypto.KeyVersion != int(protocol.Version) {
		t.Fatalf("crypto.KeyVersion = %d but protocol.Version = %d: bump them together", crypto.KeyVersion, protocol.Version)
	}
}

// ---- copy metadata and image validation ---------------------------------------------------

func TestCopyMetadataRoundTripsAtMillisecondResolution(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	copied := time.Now().Add(-20 * time.Second).Truncate(time.Millisecond)

	m, err := SealItem(tx, sender, clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText}, CopyMeta{CopiedAt: copied, Seq: 41})
	if err != nil {
		t.Fatal(err)
	}
	_, _, meta, err := OpenItem(rx, m)
	if err != nil || !meta.CopiedAt.Equal(copied) || meta.Seq != 41 {
		t.Fatalf("meta = %+v err = %v, want %v / 41", meta, err, copied)
	}
}

// The copy metadata is inside the sealed body: the plaintext header and body reveal no copy time.
func TestCopyTimeIsNotVisibleOnTheWire(t *testing.T) {
	tx := cipher(t, "pw")
	copied := time.Date(2026, 10, 3, 12, 34, 56, 789_000_000, time.UTC)
	m, _ := SealItem(tx, sender, clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText}, CopyMeta{CopiedAt: copied, Seq: 7})

	ms := uint64(copied.UnixMilli())
	var needle [8]byte
	for i := 0; i < 8; i++ {
		needle[7-i] = byte(ms >> (8 * i))
	}
	wire := append(m.Header.Bytes(), m.Body...)
	if bytes.Contains(wire, needle[:]) {
		t.Fatal("the copy time appears in the clear on the wire")
	}
}

// A far-future copy time would win every conflict forever; it is refused. Old copy times are fine
// (they simply lose conflicts).
func TestFutureCopyTimeIsRefused(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	now := time.Now()

	for name, tc := range map[string]struct {
		at time.Time
		ok bool
	}{
		"now":            {now, true},
		"an hour ago":    {now.Add(-time.Hour), true},
		"within skew":    {now.Add(MaxFutureSkew - 5*time.Second), true},
		"just past skew": {now.Add(MaxFutureSkew + 5*time.Second), false},
		"year 2999":      {time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC), false},
	} {
		m, err := SealItem(tx, sender, clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText}, CopyMeta{CopiedAt: tc.at})
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = OpenItemAt(rx, m, now)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.ok && !errors.Is(err, ErrCopyTimeInFuture) {
			t.Errorf("%s: got %v, want ErrCopyTimeInFuture", name, err)
		}
	}
}

// Sealed plaintext without the metadata prefix (or with an unknown version) is refused, even though
// it authenticates: a peer on a different build must not be half-understood.
func TestMalformedCopyMetadataIsRefused(t *testing.T) {
	tx := cipher(t, "pw")
	h := protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatText}

	for name, plaintext := range map[string][]byte{
		"empty":           {},
		"too short":       {1, 2, 3},
		"unknown version": append([]byte{9}, make([]byte, 16)...),
		"version zero":    make([]byte, 17),
	} {
		hh := h
		hh.Length = uint32(crypto.SealOverhead + len(plaintext))
		body, err := tx.Seal(plaintext, sender, hh.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := OpenItem(cipher(t, "pw"), protocol.Message{Header: hh, Body: body}); !errors.Is(err, ErrBadCopyMeta) {
			t.Errorf("%s: got %v, want ErrBadCopyMeta", name, err)
		}
	}
}

// A hostile peer holding the password sends an "image" that declares a billion pixels. It must be
// refused when opened (the receiving user's image viewer would decode it) and never sealed by us.
func TestImagesAreValidatedBothWays(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")

	if _, err := SealItem(tx, sender, clipboard.Item{Data: []byte("not a png"), Format: clipboard.FormatPNG}, CopyNow()); !errors.Is(err, clipboard.ErrInvalid) {
		t.Fatalf("sealing an invalid png: %v", err)
	}

	// Bypass SealItem's check, as a modified peer would, by sealing the raw plaintext directly.
	h := protocol.Header{Version: protocol.Version, Type: protocol.TypeClip, Format: protocol.FormatPNG}
	bomb := pngClaiming(50000, 50000)
	plaintext := append(CopyNow().marshal(), bomb...)
	h.Length = uint32(crypto.SealOverhead + len(plaintext))
	body, err := tx.Seal(plaintext, sender, h.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := OpenItem(rx, protocol.Message{Header: h, Body: body}); !errors.Is(err, clipboard.ErrInvalid) {
		t.Fatalf("a pixel-bomb PNG from a peer was accepted: %v", err)
	}
}

// pngClaiming builds a PNG whose IHDR declares w x h with no pixel data (valid CRCs).
func pngClaiming(w, h uint32) []byte {
	chunk := func(typ string, data []byte) []byte {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(typ), data...)))
		return b.Bytes()
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8
	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, chunk("IHDR", ihdr)...)
	return append(out, chunk("IEND", nil)...)
}

// realPNG is a small valid image. (Earlier versions of these tests sealed an 8-byte fake "PNG"; that is
// now refused, which is the point of validating images.)
func realPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 16, 16))
	img.SetGray(3, 3, color.Gray{Y: 200})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

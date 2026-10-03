package wire

import (
	"bytes"
	"errors"
	"testing"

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
		{Data: []byte{0x89, 'P', 'N', 'G', 0, 1, 2, 3}, Format: clipboard.FormatPNG},
		{Data: nil, Format: clipboard.FormatText},
	} {
		m, err := SealItem(tx, sender, item)
		if err != nil {
			t.Fatal(err)
		}
		if int(m.Header.Length) != len(m.Body) || m.Header.Type != protocol.TypeClip {
			t.Fatalf("header does not describe the body: %+v len(body)=%d", m.Header, len(m.Body))
		}

		got, from, err := OpenItem(rx, m)
		if err != nil || got.Format != item.Format || !bytes.Equal(got.Data, item.Data) || from != sender {
			t.Fatalf("round trip of %q failed: %v", item.Format, err)
		}
	}
}

// A message goes over a real byte stream, so test the whole path: seal, frame,
// parse, open.
func TestThroughTheCodec(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	m, _ := SealItem(tx, sender, clipboard.Item{Data: []byte("over the wire"), Format: clipboard.FormatText})

	var buf bytes.Buffer
	if err := protocol.WriteMessage(&buf, m); err != nil {
		t.Fatal(err)
	}
	back, err := protocol.ReadMessage(&buf, protocol.MaxPayloadSize)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := OpenItem(rx, back)
	if err != nil || string(got.Data) != "over the wire" {
		t.Fatalf("%v %q", err, got.Data)
	}
}

// The reason for binding the header: a captured message cannot be re-labelled.
func TestRelabellingAMessageIsDetected(t *testing.T) {
	tx := cipher(t, "pw")
	orig, _ := SealItem(tx, sender, clipboard.Item{Data: []byte("a text clip"), Format: clipboard.FormatText})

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
		_, _, err := OpenItem(cipher(t, "pw"), m)
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	// And specifically: the text/png relabel is caught by AUTHENTICATION, not by a type check.
	m := orig
	m.Header.Format = protocol.FormatPNG
	if _, _, err := OpenItem(cipher(t, "pw"), m); !errors.Is(err, crypto.ErrInvalidPassword) {
		t.Fatalf("format relabel: got %v, want an authentication failure", err)
	}
}

func TestOpenItemRefusesOtherMessageTypes(t *testing.T) {
	rx := cipher(t, "pw")
	m := protocol.Message{Header: protocol.Header{Version: protocol.Version, Type: protocol.TypeRef, Format: protocol.FormatText, Length: 0}}
	if _, _, err := OpenItem(rx, m); !errors.Is(err, ErrUnexpectedType) {
		t.Fatalf("got %v", err)
	}
}

func TestSealItemRefusesUnsupportedAndOversizedItems(t *testing.T) {
	tx := cipher(t, "pw")
	if _, err := SealItem(tx, sender, clipboard.Item{Data: []byte("<b>x</b>"), Format: clipboard.FormatHTML}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("html: got %v", err)
	}
	if _, err := SealItem(tx, sender, clipboard.Item{Data: []byte("x"), Format: "application/x-unknown"}); !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("unknown: got %v", err)
	}
	big := make([]byte, protocol.MaxPayloadSize)
	if _, err := SealItem(tx, sender, clipboard.Item{Data: big, Format: clipboard.FormatText}); !errors.Is(err, protocol.ErrPayloadTooLarge) {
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
	m, _ := SealItem(cipher(t, "right"), sender, clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText})
	if _, _, err := OpenItem(cipher(t, "wrong"), m); !errors.Is(err, crypto.ErrInvalidPassword) {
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

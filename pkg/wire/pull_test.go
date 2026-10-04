package wire

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

func sampleRef(item clipboard.Item) Ref {
	return Ref{
		Meta:   CopyMeta{CopiedAt: time.UnixMilli(time.Now().UnixMilli()), Seq: 7},
		Format: item.Format,
		Size:   uint64(len(item.Data)),
		Hash:   sha256.Sum256(item.Data),
		Token:  Token{9, 9, 9},
		Port:   4242,
	}
}

func TestRefFetchDataRoundTrip(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	item := clipboard.Item{Data: realPNG(t), Format: clipboard.FormatPNG}
	ref := sampleRef(item)

	m, err := SealRef(tx, sender, ref)
	if err != nil || m.Header.Type != protocol.TypeRef || int(m.Header.Length) != len(m.Body) {
		t.Fatalf("SealRef: %+v %v", m.Header, err)
	}
	got, from, err := OpenRef(rx, m)
	if err != nil || got != ref || from != sender {
		t.Fatalf("OpenRef = %+v %v %v", got, from, err)
	}

	f, err := SealFetch(rx, sender, ref.Token)
	if err != nil || f.Header.Type != protocol.TypeFetch {
		t.Fatal(err)
	}
	tok, _, err := OpenFetch(tx, f)
	if err != nil || tok != ref.Token {
		t.Fatalf("OpenFetch = %v %v", tok, err)
	}

	d, err := SealData(tx, sender, ref.Token, item)
	if err != nil || d.Header.Type != protocol.TypeData {
		t.Fatal(err)
	}
	back, err := OpenData(rx, d, ref)
	if err != nil || !bytes.Equal(back.Data, item.Data) || back.Format != item.Format {
		t.Fatalf("OpenData: %v", err)
	}
}

// A type-confused message must not open as another type: the type is in the authenticated header.
func TestMessageTypesAreNotInterchangeable(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	item := clipboard.Item{Data: []byte("hello"), Format: clipboard.FormatText}
	ref := sampleRef(item)

	clip, _ := SealItem(tx, sender, item, CopyNow())
	rm, _ := SealRef(tx, sender, ref)
	fm, _ := SealFetch(tx, sender, ref.Token)
	dm, _ := SealData(tx, sender, ref.Token, item)

	if _, _, err := OpenRef(rx, clip); !errors.Is(err, ErrUnexpectedType) {
		t.Errorf("clip opened as ref: %v", err)
	}
	if _, _, err := OpenFetch(rx, rm); !errors.Is(err, ErrUnexpectedType) {
		t.Errorf("ref opened as fetch: %v", err)
	}
	if _, err := OpenData(rx, fm, ref); !errors.Is(err, ErrUnexpectedType) {
		t.Errorf("fetch opened as data: %v", err)
	}
	if _, _, _, err := OpenItem(rx, dm); !errors.Is(err, ErrUnexpectedType) {
		t.Errorf("data opened as clip: %v", err)
	}

	// Even with the header retyped, the tag fails: the type is authenticated.
	retyped := rm
	retyped.Header.Type = protocol.TypeFetch
	if _, _, err := OpenFetch(rx, retyped); err == nil {
		t.Error("a retyped ref opened as a fetch")
	}
}

func TestOpenDataRefusesWhatTheRefDidNotPromise(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	item := clipboard.Item{Data: []byte("what was promised"), Format: clipboard.FormatText}
	ref := sampleRef(item)

	other := clipboard.Item{Data: []byte("what was promised!"), Format: clipboard.FormatText}
	sameLen := clipboard.Item{Data: []byte("WHAT WAS PROMISED"), Format: clipboard.FormatText}

	for name, tc := range map[string]struct {
		tok  Token
		item clipboard.Item
		want error
	}{
		"different size":  {ref.Token, other, ErrRefMismatch},
		"different bytes": {ref.Token, sameLen, ErrRefMismatch},
		"different token": {Token{1}, item, ErrRefMismatch},
	} {
		d, err := SealData(tx, sender, tc.tok, tc.item)
		if err != nil {
			// an invalid PNG cannot even be sealed: also a refusal
			continue
		}
		_, err = OpenData(rx, d, ref)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestOpenRefRefusesMalformedAndOtherPasswords(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	item := clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText}
	m, _ := SealRef(tx, sender, sampleRef(item))

	if _, _, err := OpenRef(cipher(t, "other"), m); err == nil {
		t.Error("ref opened with the wrong password")
	}

	// a well-sealed ref with a short plaintext
	h := protocol.Header{Version: protocol.Version, Type: protocol.TypeRef, Format: protocol.FormatText}
	h.Length = uint32(44 + 10)
	body, _ := tx.Seal(make([]byte, 10), sender, h.Bytes())
	if _, _, err := OpenRef(rx, protocol.Message{Header: h, Body: body}); !errors.Is(err, ErrBadRef) {
		t.Errorf("short ref: %v", err)
	}

	// a ref promising a future copy time is refused like a clip is
	future := sampleRef(item)
	future.Meta.CopiedAt = time.Now().Add(time.Hour)
	fm, _ := SealRef(tx, sender, future)
	if _, _, err := OpenRef(rx, fm); !errors.Is(err, ErrCopyTimeInFuture) {
		t.Errorf("future ref: %v", err)
	}
}

// A valid image delivered for a ref that announced text (same token) is refused: the format is part of
// what was announced.
func TestOpenDataRefusesAnotherFormat(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	png := clipboard.Item{Data: realPNG(t), Format: clipboard.FormatPNG}
	ref := sampleRef(png)
	ref.Format = clipboard.FormatText // announced as text, but the bytes and hash match the PNG

	d, err := SealData(tx, sender, ref.Token, png)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenData(rx, d, ref); !errors.Is(err, ErrRefMismatch) {
		t.Fatalf("err = %v", err)
	}
}

// "I no longer have it" is an authenticated reply, so it cannot be forged to make a receiver drop an item
// it should have fetched, and it cannot be confused with a dropped connection.
func TestGoneReplyIsAuthenticatedAndDistinct(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	ref := sampleRef(clipboard.Item{Data: []byte("x"), Format: clipboard.FormatText})

	m, err := SealGone(tx, sender, ref.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenData(rx, m, ref); !errors.Is(err, ErrGone) {
		t.Fatalf("err = %v, want ErrGone", err)
	}

	// For some other token it is not "gone" for THIS item.
	other, _ := SealGone(tx, sender, Token{5})
	if _, err := OpenData(rx, other, ref); errors.Is(err, ErrGone) || err == nil {
		t.Fatalf("a gone reply for another token was accepted as ours: %v", err)
	}

	// Wrong password: not gone, just invalid.
	if _, err := OpenData(cipher(t, "other"), m, ref); errors.Is(err, ErrGone) || err == nil {
		t.Fatalf("an unauthenticated gone reply was believed: %v", err)
	}
}

func textItem(b []byte) clipboard.Item {
	return clipboard.Item{Data: b, Format: clipboard.FormatText}
}

func cipherF(f *testing.F) *crypto.Cipher {
	f.Helper()
	c, err := crypto.NewCipherWithParams("pw", cheap)
	if err != nil {
		f.Fatal(err)
	}
	return c
}

// sampleRefBytes is a well-formed ref plaintext, the fuzzer's seed.
func sampleRefBytes() []byte {
	ref := sampleRef(textItem([]byte("seed")))
	p := ref.Meta.marshal()
	p = binary.BigEndian.AppendUint64(p, ref.Size)
	p = append(p, ref.Hash[:]...)
	p = append(p, ref.Token[:]...)
	return binary.BigEndian.AppendUint16(p, ref.Port)
}

func TestAckRoundTripAndTypeConfusion(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")
	want := Ack{Status: AckRejected, Code: CodeClockSkew, Detail: "the sender's clock is about 5 minutes behind"}

	m, err := SealAck(tx, sender, want)
	if err != nil || m.Header.Type != protocol.TypeAck || int(m.Header.Length) != len(m.Body) {
		t.Fatalf("SealAck: %+v %v", m.Header, err)
	}
	got, from, err := OpenAck(rx, m)
	if err != nil || got != want || from != sender {
		t.Fatalf("OpenAck = %+v %v %v", got, from, err)
	}

	// An ack cannot be taken for another type, nor another type for an ack, nor opened with another password.
	if _, _, _, err := OpenItem(rx, m); !errors.Is(err, ErrUnexpectedType) {
		t.Errorf("ack opened as clip: %v", err)
	}
	clip, _ := SealItem(tx, sender, textItem([]byte("x")), CopyNow())
	if _, _, err := OpenAck(rx, clip); !errors.Is(err, ErrUnexpectedType) {
		t.Errorf("clip opened as ack: %v", err)
	}
	if _, _, err := OpenAck(cipher(t, "other"), m); err == nil {
		t.Error("ack opened with the wrong password")
	}
	retyped := m
	retyped.Header.Type = protocol.TypeData
	if _, err := OpenData(rx, retyped, sampleRef(textItem([]byte("x")))); err == nil {
		t.Error("a retyped ack opened as data")
	}
}

func TestAckDetailIsBoundedAndMalformedAcksAreRefused(t *testing.T) {
	tx, rx := cipher(t, "pw"), cipher(t, "pw")

	long := Ack{Status: AckRejected, Code: CodeOther, Detail: string(bytes.Repeat([]byte("x"), 5000))}
	m, err := SealAck(tx, sender, long)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := OpenAck(rx, m)
	if err != nil || len(got.Detail) > MaxAckDetail {
		t.Fatalf("detail not bounded: %d bytes, %v", len(got.Detail), err)
	}

	for name, p := range map[string][]byte{
		"empty":          {},
		"unknown status": {99, 0},
		"unknown code":   {0, 99},
	} {
		h := protocol.Header{Version: protocol.Version, Type: protocol.TypeAck, Length: uint32(44 + len(p))}
		body, _ := tx.Seal(p, sender, h.Bytes())
		if _, _, err := OpenAck(rx, protocol.Message{Header: h, Body: body}); !errors.Is(err, ErrBadAck) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

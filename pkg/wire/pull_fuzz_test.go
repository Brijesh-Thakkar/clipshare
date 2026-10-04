package wire

import (
	"crypto/sha256"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

// FuzzOpenPullMessages feeds arbitrary AUTHENTICATED plaintexts (a hostile password holder can send any
// bytes inside a valid seal) to the ref, fetch and data parsers: none may panic, and a data reply is only
// ever accepted when it matches the ref.
func FuzzOpenPullMessages(f *testing.F) {
	tx, rx := cipherF(f), cipherF(f)
	good := sampleRefBytes()
	f.Add(uint8(0), good, uint8(1))
	f.Add(uint8(1), make([]byte, 16), uint8(0))
	f.Add(uint8(2), append(make([]byte, 16), []byte("content")...), uint8(1))
	f.Add(uint8(2), []byte{}, uint8(0))
	f.Add(uint8(0), good[:len(good)-1], uint8(1))

	f.Fuzz(func(t *testing.T, kind uint8, plaintext []byte, format uint8) {
		types := []protocol.MessageType{protocol.TypeRef, protocol.TypeFetch, protocol.TypeData, protocol.TypeAck}
		typ := types[int(kind)%len(types)]
		fm := protocol.FormatID(format % 4)

		h := protocol.Header{Version: protocol.Version, Type: typ, Format: fm, Length: uint32(44 + len(plaintext))}
		body, err := tx.Seal(plaintext, sender, h.Bytes())
		if err != nil {
			return
		}
		m := protocol.Message{Header: h, Body: body}

		switch typ {
		case protocol.TypeRef:
			_, _, _ = OpenRef(rx, m)
		case protocol.TypeFetch:
			_, _, _ = OpenFetch(rx, m)
		case protocol.TypeAck:
			if a, _, err := OpenAck(rx, m); err == nil && (len(a.Detail) > MaxAckDetail || a.Status > AckRejected || a.Code > CodeOther) {
				t.Fatalf("accepted an out-of-range ack: %+v", a)
			}
		case protocol.TypeData:
			ref := sampleRef(textItem(plaintext))
			item, err := OpenData(rx, m, ref)
			if err == nil {
				if uint64(len(item.Data)) != ref.Size || sha256.Sum256(item.Data) != ref.Hash {
					t.Fatalf("accepted data that does not match its ref")
				}
			}
		}
	})
}

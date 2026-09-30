package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

func TestFrameRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		item clipboard.Item
	}{
		{
			name: "text payload",
			item: clipboard.Item{
				Data:   []byte("clipshare-test-123"),
				Format: clipboard.FormatText,
			},
		},
		{
			name: "single byte payload",
			item: clipboard.Item{
				Data:   []byte("a"),
				Format: clipboard.FormatText,
			},
		},
		{
			name: "large text payload",
			item: clipboard.Item{
				Data:   bytes.Repeat([]byte("x"), 1024),
				Format: clipboard.FormatText,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buffer bytes.Buffer

			// Encode the clipboard item into the wire format.
			if err := WriteFrame(&buffer, tt.item); err != nil {
				t.Fatalf("WriteFrame() failed: %v", err)
			}

			// Decode the wire format back into a clipboard item.
			got, err := ReadFrame(&buffer)
			if err != nil {
				t.Fatalf("ReadFrame() failed: %v", err)
			}

			// Verify the format.
			if got.Format != tt.item.Format {
				t.Fatalf(
					"format mismatch: got %q, want %q",
					got.Format,
					tt.item.Format,
				)
			}

			// Verify the raw payload bytes.
			if !bytes.Equal(got.Data, tt.item.Data) {
				t.Fatalf(
					"data mismatch: got %q, want %q",
					got.Data,
					tt.item.Data,
				)
			}
		})
	}
}

func TestWriteFrameEmptyPayload(t *testing.T) {
	item := clipboard.Item{
		Data:   []byte{},
		Format: clipboard.FormatText,
	}

	var buffer bytes.Buffer

	if err := WriteFrame(&buffer, item); err != nil {
		t.Fatalf("WriteFrame() failed for empty payload: %v", err)
	}

	got, err := ReadFrame(&buffer)
	if err != nil {
		t.Fatalf("ReadFrame() failed for empty payload: %v", err)
	}

	if got.Format != clipboard.FormatText {
		t.Fatalf(
			"format mismatch: got %q, want %q",
			got.Format,
			clipboard.FormatText,
		)
	}

	if len(got.Data) != 0 {
		t.Fatalf(
			"expected empty payload, got %d bytes",
			len(got.Data),
		)
	}
}

func TestWriteFramePayloadTooLarge(t *testing.T) {
	item := clipboard.Item{
		Data:   make([]byte, MaxPayloadSize),
		Format: clipboard.FormatText,
	}

	var buffer bytes.Buffer

	// The payload consists of:
	//
	//   1 format byte + MaxPayloadSize data bytes
	//
	// Therefore the total payload exceeds MaxPayloadSize.
	err := WriteFrame(&buffer, item)

	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf(
			"expected ErrPayloadTooLarge, got %v",
			err,
		)
	}
}

func TestReadFramePayloadTooLarge(t *testing.T) {
	var buffer bytes.Buffer

	// Construct a malicious frame claiming a payload larger
	// than the allowed maximum.
	var lengthBuffer [4]byte

	binary.BigEndian.PutUint32(
		lengthBuffer[:],
		uint32(MaxPayloadSize+1),
	)

	buffer.Write(lengthBuffer[:])

	_, err := ReadFrame(&buffer)

	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf(
			"expected ErrPayloadTooLarge, got %v",
			err,
		)
	}
}

func TestReadFrameUnknownFormat(t *testing.T) {
	var buffer bytes.Buffer

	// Payload length = 1 because the payload contains only
	// the format byte.
	var lengthBuffer [4]byte

	binary.BigEndian.PutUint32(
		lengthBuffer[:],
		1,
	)

	buffer.Write(lengthBuffer[:])

	// 0xFF is not a format type currently supported by ClipShare.
	buffer.WriteByte(0xFF)

	_, err := ReadFrame(&buffer)

	if !errors.Is(err, ErrUnknownFormat) {
		t.Fatalf(
			"expected ErrUnknownFormat, got %v",
			err,
		)
	}
}

func TestReadFrameTruncatedHeader(t *testing.T) {
	var buffer bytes.Buffer

	// Only three bytes of the required four-byte length header.
	buffer.Write([]byte{0, 0, 0})

	_, err := ReadFrame(&buffer)

	if err == nil {
		t.Fatal("expected error for truncated frame header")
	}
}

func TestReadFrameTruncatedPayload(t *testing.T) {
	var buffer bytes.Buffer

	// Payload length = 5:
	//
	//   1 format byte
	//   4 data bytes
	//
	// But we will provide only 2 data bytes.
	var lengthBuffer [4]byte

	binary.BigEndian.PutUint32(
		lengthBuffer[:],
		5,
	)

	buffer.Write(lengthBuffer[:])

	// Format.
	buffer.WriteByte(TypeFormatText)

	// Only two of the required four data bytes.
	buffer.Write([]byte("ab"))

	_, err := ReadFrame(&buffer)

	if err == nil {
		t.Fatal("expected error for truncated frame payload")
	}
}

// TestReadFrameDoesNotPreallocateDeclaredLength: a hostile peer declares a
// near-maximum length and then sends almost nothing. Memory must track the
// bytes actually received, not the length the peer claims, otherwise each
// idle connection pins MaxPayloadSize of RAM. (Against the old parser this
// failed: 10493272 bytes allocated for 4 bytes received.)
func TestReadFrameDoesNotPreallocateDeclaredLength(t *testing.T) {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], MaxPayloadSize) // claims ~10 MiB
	hdr[4] = TypeFormatText
	r := io.MultiReader(bytes.NewReader(hdr[:]), bytes.NewReader([]byte("tiny")))

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := ReadFrame(r)
	runtime.ReadMemStats(&after)

	if err == nil {
		t.Fatal("truncated frame must fail")
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
		t.Fatalf("allocated %d bytes for a frame that delivered 4; want < 1 MiB", got)
	}
}

func TestReadFrameLimitHonoursCallerLimit(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, clipboard.Item{Data: make([]byte, 2000), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFrameLimit(bytes.NewReader(buf.Bytes()), 1000); !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("got %v, want ErrPayloadTooLarge", err)
	}
	if _, err := ReadFrameLimit(bytes.NewReader(buf.Bytes()), 4000); err != nil {
		t.Fatalf("within limit: %v", err)
	}
}

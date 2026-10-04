package x11

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/internal/xtest"
	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// Large X11 selections travel by the INCR protocol (ICCCM 2.7.2). These tests use internal/xtest's hand-written
// owner and requestor, which force and OBSERVE INCR, because a real application (GTK, Qt, a browser) is a
// different owner/requestor than xclip.

// A real application serving a multi-megabyte image answers by INCR. The daemon's read must reassemble it
// exactly. The owner records that it really did use INCR, so a green result cannot be an accident of size.
func TestReadReassemblesAnImageServedByIncr(t *testing.T) {
	display := privateDisplay(t)
	png := xtest.NoisePNG(t, 6<<20)
	o := xtest.StartIncrOwner(t, display, png, true, 0)

	x := &Clipboard{Display: display, MaxBytes: 10 << 20}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	item, err := x.Read(ctx, clipboard.FormatPNG)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !o.UsedIncr() {
		t.Fatal("the owner never used INCR: this test proved nothing")
	}
	if !bytes.Equal(item.Data, png) {
		t.Fatalf("reassembled %d bytes, want %d identical bytes", len(item.Data), len(png))
	}
}

// The other direction: the daemon WRITES a large image (xclip owns the selection) and an application pastes
// it. Whether xclip answers by INCR is observed, not assumed; either way the bytes must arrive intact.
func TestWrittenLargeImageIsPastedIntactByAForeignRequestor(t *testing.T) {
	display := privateDisplay(t)
	png := xtest.NoisePNG(t, 6<<20)

	x := &Clipboard{Display: display, MaxBytes: 10 << 20}
	if err := x.Write(ctx5(t), clipboard.Item{Data: png, Format: clipboard.FormatPNG}); err != nil {
		t.Fatal(err)
	}

	got, usedIncr := xtest.RequestPNG(t, display)
	t.Logf("a foreign requestor pasted %d bytes; INCR used by xclip as owner: %v", len(got), usedIncr)

	if !bytes.Equal(got, png) {
		t.Fatalf("pasted %d bytes, want %d identical bytes", len(got), len(png))
	}
}

// The size cap must hold while the transfer is incremental too: a selection that turns out larger than the
// cap is refused and xclip stopped, not buffered.
func TestIncrTransferLargerThanTheCapIsRefused(t *testing.T) {
	display := privateDisplay(t)
	xtest.StartIncrOwner(t, display, xtest.NoisePNG(t, 3<<20), true, 0)

	x := &Clipboard{Display: display, MaxBytes: 1 << 20}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := x.Read(ctx, clipboard.FormatPNG); !errors.Is(err, clipboard.ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

// An owner that starts an INCR transfer and then goes silent must not hang the daemon: the read ends when its
// context does, and xclip is not left running.
func TestStalledIncrOwnerCannotHangARead(t *testing.T) {
	display := privateDisplay(t)
	xtest.StartIncrOwner(t, display, xtest.NoisePNG(t, 3<<20), true, 2) // two chunks, then silence

	x := &Clipboard{Display: display, MaxBytes: 10 << 20}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	_, err := x.Read(ctx, clipboard.FormatPNG)
	if err == nil {
		t.Fatal("a stalled transfer produced an item")
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("Read took %s to give up on a stalled owner", took)
	}
}

// The caller's context is the daemon's lifetime context, which has no deadline. A stalled owner must
// therefore be bounded by the backend itself, or one hung application would stop the daemon noticing any
// further copy (the watcher is blocked in the read).
func TestStalledIncrOwnerIsBoundedByTheBackendsOwnTimeout(t *testing.T) {
	display := privateDisplay(t)
	xtest.StartIncrOwner(t, display, xtest.NoisePNG(t, 3<<20), true, 2)

	x := &Clipboard{Display: display, MaxBytes: 10 << 20, Timeout: 2 * time.Second}

	start := time.Now()
	_, err := x.Read(context.Background(), clipboard.FormatPNG) // no deadline from the caller
	if err == nil {
		t.Fatal("a stalled transfer produced an item")
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("Read took %s: the backend did not bound a stalled owner", took)
	}
	if !errors.Is(err, clipboard.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable (a timeout is not an empty clipboard)", err)
	}
}

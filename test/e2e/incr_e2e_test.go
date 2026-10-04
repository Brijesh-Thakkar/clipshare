package e2e

import (
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/internal/xtest"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
)

// A foreign application (not xclip) owns the clipboard with a multi-megabyte image that it serves by INCR,
// as GTK, Qt and browsers do. The real daemon must read it through the real xclip and deliver exactly those
// bytes to a genuine peer. The owner records that it used INCR, so the test cannot pass by accident of size.
func TestDaemonSyncsALargeImageServedByIncr(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	display := privateXvfb(t)
	udp, logs := startDaemonOnDisplay(t, display, "-pull-threshold", "0")

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	peer := startReceiver(t, udp, cipher)

	// Let the peer be discovered first: a held item would also arrive, but this keeps the test about INCR.
	copyOnDisplay(t, display, "warm-up")
	if got := peer.next(t, "the warm-up text"); got != "warm-up" {
		t.Fatalf("got %q", got)
	}

	png := xtest.NoisePNG(t, 6<<20)
	owner := xtest.StartIncrOwner(t, display, png, true, 0)

	got := peer.next(t, "the large image")
	if !owner.UsedIncr() {
		t.Fatal("the foreign owner never used INCR: this test proved nothing")
	}
	if got != string(png) {
		t.Fatalf("peer received %d bytes, want %d identical bytes", len(got), len(png))
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("daemon logged errors:\n%s", logs.String())
	}
}

// An application that starts an INCR transfer and then hangs must not stop the daemon noticing later copies.
// Before the backend bounded its xclip runs, the watcher stayed blocked in that read forever.
func TestDaemonRecoversFromAnOwnerThatStallsMidTransfer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	display := privateXvfb(t)
	udp, logs := startDaemonOnDisplay(t, display, "-pull-threshold", "0")

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	peer := startReceiver(t, udp, cipher)

	copyOnDisplay(t, display, "warm-up")
	peer.next(t, "the warm-up text")

	owner := xtest.StartIncrOwner(t, display, xtest.NoisePNG(t, 3<<20), true, 2) // two chunks, then silence
	// The daemon is inside the stalled read once the owner has been asked for the image.
	eventually(t, "the daemon to request the image from the stalled owner", 15*time.Second, func() bool { return owner.Served() > 0 })

	copyOnDisplay(t, display, "after the hang") // another application takes the clipboard

	// The daemon gives up on the stalled owner after its read timeout (20 s), then sees this copy.
	deadline := time.After(90 * time.Second)
	for {
		select {
		case <-deadline:
			t.Fatalf("the daemon never recovered; logs:\n%s", logs.String())
		case s := <-peer.items:
			if s == "after the hang" {
				return
			}
		}
	}
}

// Applications may offer an image only in a format ClipShare does not carry (BMP, JPEG, TIFF ...). Those
// copies are not synced (a known limitation, see STATUS.md), but they must not wedge the daemon or leak a
// half-converted item: a later text copy still goes through. The assertion is ordered, not timed: items reach
// the peer in the order they were detected, so if the BMP had been sent it would arrive BEFORE the text.
func TestImageOnlyInAnUnsupportedFormatIsIgnoredAndDoesNotBlockLaterCopies(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	display := privateXvfb(t)
	udp, logs := startDaemonOnDisplay(t, display, "-pull-threshold", "0")

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	peer := startReceiver(t, udp, cipher)

	copyOnDisplay(t, display, "warm-up")
	peer.next(t, "the warm-up text")

	for _, target := range []string{"image/bmp", "image/jpeg", "image/tiff"} {
		cmd := exec.Command("xclip", "-selection", "clipboard", "-t", target, "-i")
		cmd.Env = displayEnv(display)
		cmd.Stdin = strings.NewReader("BM" + strings.Repeat("\x00", 200))
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond) // past the coalescing of rapid changes
	}

	copyOnDisplay(t, display, "text after the unsupported images")
	if got := peer.next(t, "the text copied after the unsupported images"); got != "text after the unsupported images" {
		t.Fatalf("the first item after the warm-up was %d bytes %q: an unsupported image was sent", len(got), got[:min(len(got), 20)])
	}
	if strings.Contains(logs.String(), "level=ERROR") || strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("an unsupported image produced warnings or errors:\n%s", logs.String())
	}
}

package x11

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// privateDisplay starts a throwaway Xvfb X server and returns its display name, or skips the
// test. Tests must NEVER use the ambient $DISPLAY: on a developer's desktop that is the real
// clipboard, and this test used to overwrite it on every `go test` run.
func privateDisplay(t *testing.T) string {
	t.Helper()

	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("xclip is not installed")
	}
	if _, err := exec.LookPath("Xvfb"); err != nil {
		t.Skip("Xvfb is not installed; refusing to run clipboard tests against the real $DISPLAY")
	}

	for n := 90; n < 190; n++ {
		if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
			continue // in use
		}

		display := fmt.Sprintf(":%d", n)
		cmd := exec.Command("Xvfb", display, "-nolisten", "tcp", "-screen", "0", "64x64x8")
		if err := cmd.Start(); err != nil {
			t.Skipf("cannot start Xvfb: %v", err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

		for i := 0; i < 100; i++ {
			if _, err := os.Stat(fmt.Sprintf("/tmp/.X11-unix/X%d", n)); err == nil {
				return display
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Skip("Xvfb did not come up")
	}

	t.Skip("no free X display number")
	return ""
}

func TestClipboardRoundTrip(t *testing.T) {
	// An environment-dependent integration test: needs xclip and Xvfb. It runs against a
	// PRIVATE X server, never the ambient $DISPLAY.
	display := privateDisplay(t)

	// Create a timeout so the test cannot hang forever if the
	// X11/XWayland clipboard is unavailable.
	ctx, cancel := context.WithTimeout(
		context.Background(),
		2*time.Second,
	)
	defer cancel()

	board := &Clipboard{Display: display}

	// Use deterministic test data instead of whatever happens
	// to be in the user's clipboard.
	expected := []byte("clipshare-test-123")

	item := clipboard.Item{
		Data:   expected,
		Format: clipboard.FormatText,
	}

	// Write our known test data to the clipboard.
	if err := board.Write(ctx, item); err != nil {
		t.Fatalf("failed to write clipboard: %v", err)
	}

	// Read the clipboard back.
	got, err := board.Read(ctx, clipboard.FormatText)
	if err != nil {
		t.Fatalf("failed to read clipboard: %v", err)
	}

	// Verify that the format was preserved.
	if got.Format != clipboard.FormatText {
		t.Fatalf(
			"unexpected clipboard format: got %q, want %q",
			got.Format,
			clipboard.FormatText,
		)
	}

	// Compare the raw bytes returned by the clipboard against
	// the exact bytes that we originally wrote.
	if !bytes.Equal(got.Data, expected) {
		t.Fatalf(
			"clipboard round-trip mismatch: got %q, want %q",
			got.Data,
			expected,
		)
	}

	t.Logf(
		"clipboard round-trip successful: %q",
		got.Data,
	)
}

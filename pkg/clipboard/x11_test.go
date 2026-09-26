package clipboard

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestX11ClipboardRoundTrip(t *testing.T) {
	// This is an environment-dependent integration test.
	//
	// A real X11/XWayland display is required for xclip to work.
	// Skip the test when no display is available, such as in a
	// headless local environment.
	if os.Getenv("DISPLAY") == "" {
		t.Skip(
			"skipping X11 clipboard test: DISPLAY environment variable not set",
		)
	}

	// If xclip is not installed, skip the test instead of treating
	// the missing system dependency as an application bug.
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("xclip is not installed")
	}

	// Create a timeout so the test cannot hang forever if the
	// X11/XWayland clipboard is unavailable.
	ctx, cancel := context.WithTimeout(
		context.Background(),
		2*time.Second,
	)
	defer cancel()

	clipboard := &X11Clipboard{}

	// Use deterministic test data instead of whatever happens
	// to be in the user's clipboard.
	expected := []byte("clipshare-test-123")

	item := Item{
		Data:   expected,
		Format: FormatText,
	}

	// Write our known test data to the clipboard.
	if err := clipboard.Write(ctx, item); err != nil {
		t.Fatalf("failed to write clipboard: %v", err)
	}

	// Read the clipboard back.
	got, err := clipboard.Read(ctx, FormatText)
	if err != nil {
		t.Fatalf("failed to read clipboard: %v", err)
	}

	// Verify that the format was preserved.
	if got.Format != FormatText {
		t.Fatalf(
			"unexpected clipboard format: got %q, want %q",
			got.Format,
			FormatText,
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

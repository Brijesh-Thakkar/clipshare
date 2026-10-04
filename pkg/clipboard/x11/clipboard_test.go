package x11

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
)

// privateDisplay starts a throwaway Xvfb X server and returns its display name, or skips the
// test. Tests must NEVER use the ambient $DISPLAY: on a developer's desktop that is the real
// clipboard, and this test used to overwrite it on every `go test` run.
// xvfbs maps a private display name to its server process so a test can stop it.
var xvfbs sync.Map

func killDisplay(t testing.TB, display string) {
	t.Helper()
	v, ok := xvfbs.Load(display)
	if !ok {
		t.Fatalf("no private server for %s", display)
	}
	_ = v.(*exec.Cmd).Process.Kill()
}

func privateDisplay(t testing.TB) string {
	t.Helper()

	// Missing tools are a legitimate reason to skip. Anything else going wrong once the tools
	// ARE present must FAIL: a silently skipped clipboard test is worse than no test.
	// CLIPSHARE_REQUIRE_X11 is set in CI: there, missing tools mean the job is misconfigured and
	// the tests must FAIL rather than be skipped into a green build.
	missing := func(msg string) {
		if os.Getenv("CLIPSHARE_REQUIRE_X11") != "" {
			t.Fatalf("%s (CLIPSHARE_REQUIRE_X11 is set, so this is a failure, not a skip)", msg)
		}
		t.Skip(msg)
	}
	if _, err := exec.LookPath("xclip"); err != nil {
		missing("xclip is not installed")
	}
	if _, err := exec.LookPath("Xvfb"); err != nil {
		missing("Xvfb is not installed; refusing to run clipboard tests against the real $DISPLAY")
	}

	// -displayfd makes Xvfb choose a free display number itself and report it once it is ready:
	// no scanning for numbers, no collisions with a real desktop, no stale-socket confusion.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cmd := exec.Command("Xvfb", "-displayfd", "3", "-nolisten", "tcp", "-screen", "0", "64x64x8")
	cmd.ExtraFiles = []*os.File{w}
	if err := cmd.Start(); err != nil {
		w.Close()
		t.Fatalf("cannot start Xvfb: %v", err)
	}
	w.Close() // the child holds its own copy

	type result struct {
		n   string
		err error
	}
	got := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		got <- result{strings.TrimSpace(line), err}
	}()

	var res result
	select {
	case res = <-got:
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("Xvfb did not report a display within 15 s")
	}
	if res.err != nil || res.n == "" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("Xvfb failed to start (displayfd: %q, %v)", res.n, res.err)
	}

	display := ":" + res.n
	xvfbs.Store(display, cmd)

	t.Cleanup(func() {
		// SIGTERM lets Xvfb remove its own socket and lock file; SIGKILL would leave stale ones.
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		xvfbs.Delete(display)
		_ = os.Remove("/tmp/.X11-unix/X" + res.n)
		_ = os.Remove("/tmp/.X" + res.n + "-lock")
	})

	return display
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

// ---- images, targets and limits (all against a PRIVATE X server) ---------------------------

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, w, h))
	for i := 0; i < w && i < 50; i++ {
		img.SetGray(i, i%h, color.Gray{Y: uint8(i * 5)})
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// setRaw puts data on the private display's clipboard under an arbitrary X target, bypassing
// this package's own validation, to play the part of another application.
func setRaw(t *testing.T, display, target string, data []byte) {
	t.Helper()
	cmd := exec.Command("xclip", "-selection", "clipboard", "-t", target, "-i")
	cmd.Env = append(os.Environ(), "DISPLAY="+display)
	cmd.Env = removeEnv(cmd.Env, "XAUTHORITY")
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Run(); err != nil {
		t.Fatalf("setRaw(%s): %v", target, err)
	}
}

func removeEnv(env []string, key string) []string {
	var out []string
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

func ctx5(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestPNGRoundTripAndFormats(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	// Nothing on a fresh server's clipboard.
	if _, err := c.Formats(ctx); !errors.Is(err, clipboard.ErrEmpty) {
		t.Fatalf("empty clipboard: Formats err = %v, want ErrEmpty", err)
	}

	img := testPNG(t, 200, 100)
	if err := c.Write(ctx, clipboard.Item{Data: img, Format: clipboard.FormatPNG}); err != nil {
		t.Fatalf("write png: %v", err)
	}

	formats, err := c.Formats(ctx)
	if err != nil || len(formats) != 1 || formats[0] != clipboard.FormatPNG {
		t.Fatalf("Formats after a PNG write = %v, %v; want [image/png]", formats, err)
	}

	got, err := c.Read(ctx, clipboard.FormatPNG)
	if err != nil || got.Format != clipboard.FormatPNG || !bytes.Equal(got.Data, img) {
		t.Fatalf("png round trip failed: %v (got %d bytes, want %d)", err, len(got.Data), len(img))
	}

	// Writing text replaces it; Formats follows.
	if err := c.Write(ctx, clipboard.Item{Data: []byte("now text"), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}
	formats, _ = c.Formats(ctx)
	if len(formats) != 1 || formats[0] != clipboard.FormatText {
		t.Fatalf("Formats after a text write = %v", formats)
	}
}

// Another application offering BOTH an image and text (a browser's "copy image"): the image
// is reported first. (xclip can only own one target at a time, so the ordering rule is tested
// on the parsed target list.)
func TestFormatsPutsAnImageBeforeText(t *testing.T) {
	got := orderFor([]string{"TARGETS", "text/html", "UTF8_STRING", "image/png"})
	if len(got) != 2 || got[0] != clipboard.FormatPNG || got[1] != clipboard.FormatText {
		t.Fatalf("ordering = %v", got)
	}

	for name, targets := range map[string][]string{
		"only html":       {"TARGETS", "text/html"},
		"nothing":         nil,
		"unknown targets": {"TARGETS", "application/x-foo", "TIMESTAMP"},
	} {
		if got := orderFor(targets); len(got) != 0 {
			t.Errorf("%s: %v", name, got)
		}
	}

	// UTF8_STRING must be preferred to Latin-1 STRING when reading text.
	if textTargets[0] != "UTF8_STRING" || textTargets[len(textTargets)-2] != "STRING" {
		t.Fatalf("text target preference changed: %v", textTargets)
	}
}

// A clipboard holding only formats we do not carry is NOT "empty": the user copied something and expects it to sync, so
// the backend says what was offered (and the daemon logs it). It is also never reported as content. (This test used to
// require ErrEmpty, which made such copies vanish without a trace.)
func TestUnsupportedTargetsAreReportedAsUnsupportedNotAsContentOrAsEmpty(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	setRaw(t, display, "text/html", []byte("<b>rich</b>"))

	_, err := c.Formats(ctx)
	var nsf *clipboard.NoSupportedFormatError
	if !errors.Is(err, clipboard.ErrNoSupportedFormat) || !errors.As(err, &nsf) {
		t.Fatalf("a clipboard holding only text/html: Formats err = %v, want a NoSupportedFormatError", err)
	}
	found := false
	for _, o := range nsf.Offered {
		if o == "text/html" {
			found = true
		}
		if o == "TARGETS" || o == "TIMESTAMP" {
			t.Errorf("housekeeping target %q listed as offered content", o)
		}
	}
	if !found {
		t.Fatalf("the offered formats do not include text/html: %v", nsf.Offered)
	}
}

func TestReadRefusesAnOversizedSelectionWithoutBufferingIt(t *testing.T) {
	display := privateDisplay(t)
	big := &Clipboard{Display: display, MaxBytes: 1000}
	ctx := ctx5(t)

	setRaw(t, display, "UTF8_STRING", bytes.Repeat([]byte("x"), 200_000))

	if _, err := big.Read(ctx, clipboard.FormatText); !errors.Is(err, clipboard.ErrTooLarge) {
		t.Fatalf("got %v, want ErrTooLarge", err)
	}

	// And a limit that fits succeeds.
	ok := &Clipboard{Display: display, MaxBytes: 300_000}
	if got, err := ok.Read(ctx, clipboard.FormatText); err != nil || len(got.Data) != 200_000 {
		t.Fatalf("within the limit: %v (%d bytes)", err, len(got.Data))
	}

	// Writes are bounded by the same limit.
	if err := big.Write(ctx, clipboard.Item{Data: bytes.Repeat([]byte("y"), 2000), Format: clipboard.FormatText}); !errors.Is(err, clipboard.ErrTooLarge) {
		t.Fatalf("oversized write: got %v", err)
	}
}

// A selection owner that CLAIMS image/png but supplies something else must not be forwarded to peers.
func TestReadValidatesImagesFromOtherApplications(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	setRaw(t, display, "image/png", []byte("this is not a PNG at all"))
	if _, err := c.Read(ctx, clipboard.FormatPNG); !errors.Is(err, clipboard.ErrInvalid) {
		t.Fatalf("a fake PNG was returned: %v", err)
	}
}

// An invalid image is refused at Write time and NOT placed on the clipboard.
func TestWriteRefusesInvalidImagesAndLeavesTheClipboardAlone(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	if err := c.Write(ctx, clipboard.Item{Data: []byte("some earlier text"), Format: clipboard.FormatText}); err != nil {
		t.Fatal(err)
	}

	if err := c.Write(ctx, clipboard.Item{Data: []byte("not a png"), Format: clipboard.FormatPNG}); !errors.Is(err, clipboard.ErrInvalid) {
		t.Fatalf("got %v, want ErrInvalid", err)
	}

	got, err := c.Read(ctx, clipboard.FormatText)
	if err != nil || string(got.Data) != "some earlier text" {
		t.Fatalf("the refused write disturbed the clipboard: %v %q", err, got.Data)
	}
}

func TestUnsupportedFormatsAreRefused(t *testing.T) {
	c := &Clipboard{Display: ":99999"} // never reached
	ctx := ctx5(t)

	if _, err := c.Read(ctx, clipboard.FormatHTML); !errors.Is(err, clipboard.ErrUnsupported) {
		t.Fatalf("read html: %v", err)
	}
	if err := c.Write(ctx, clipboard.Item{Data: []byte("<b>x</b>"), Format: clipboard.FormatHTML}); !errors.Is(err, clipboard.ErrUnsupported) {
		t.Fatalf("write html: %v", err)
	}
	if err := c.Write(ctx, clipboard.Item{Format: clipboard.FormatText}); !errors.Is(err, clipboard.ErrEmpty) {
		t.Fatalf("write empty: %v", err)
	}
}

func TestMissingDisplayIsReportedAsUnavailable(t *testing.T) {
	if _, err := exec.LookPath("xclip"); err != nil {
		t.Skip("xclip is not installed")
	}
	c := &Clipboard{Display: ":59999"} // no such server
	if _, err := c.Formats(ctx5(t)); err == nil || errors.Is(err, clipboard.ErrEmpty) {
		t.Fatalf("a missing X server must not look like an empty clipboard: %v", err)
	}
}

// Owners that do not offer UTF8_STRING (older toolkits offer only STRING or text/plain) must still be
// readable. LIMITATION, stated honestly: an xclip-owned selection answers a request for ANY target with its
// data, so with xclip as the test owner the direct UTF8_STRING read always succeeds and the fallback branch in
// Read cannot be reached. What can be tested is the part that decides WHICH target to fall back to, given
// what the owner really offers; the "fall back after a failed direct read" wiring is a two-line branch
// covered only by review.
func TestFallbackPicksTheBestTargetTheOwnerOffers(t *testing.T) {
	display := privateDisplay(t)
	c := &Clipboard{Display: display}
	ctx := ctx5(t)

	for _, target := range []string{"STRING", "text/plain", "TEXT"} {
		setRaw(t, display, target, []byte("x"))

		args := c.fallbackTextArgs(ctx)
		if got := strings.Join(args, " "); !strings.Contains(got, "-t "+target) {
			t.Errorf("owner offering %s: fallback args = %q", target, got)
		}

		formats, err := c.Formats(ctx)
		if err != nil || len(formats) != 1 || formats[0] != clipboard.FormatText {
			t.Errorf("%s: Formats = %v, %v", target, formats, err)
		}
	}
}

func TestFallbackWithNoUsableTargetLetsXclipChoose(t *testing.T) {
	c := &Clipboard{Display: ":59999"} // no server: targets cannot be queried
	args := c.fallbackTextArgs(ctx5(t))
	if strings.Contains(strings.Join(args, " "), "-t") || args[len(args)-1] != "-o" {
		t.Fatalf("args = %v", args)
	}
}

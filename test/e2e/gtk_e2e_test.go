package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Genuine GTK 3 applications (Gtk.Clipboard, the API real GTK programs use) as producers and consumers,
// through two real daemons. xclip alone is a closed loop: toolkits offer many image targets, serialise images
// lazily and use INCR for large data. Needs python3 with PyGObject (GTK 3); CLIPSHARE_REQUIRE_GTK makes a
// missing prerequisite a failure instead of a skip (CI sets it).

func gtkScript(t *testing.T) string {
	t.Helper()
	missing := func(msg string) {
		if os.Getenv("CLIPSHARE_REQUIRE_GTK") != "" {
			t.Fatalf("%s (CLIPSHARE_REQUIRE_GTK is set)", msg)
		}
		t.Skip(msg)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		missing("python3 is not installed")
	}
	script, _ := filepath.Abs("testdata/gtkclip.py")
	probe := exec.Command("python3", "-c", "import gi; gi.require_version('Gtk','3.0'); from gi.repository import Gtk")
	if out, err := probe.CombinedOutput(); err != nil {
		missing("PyGObject with GTK 3 is not available: " + strings.TrimSpace(string(out)))
	}
	return script
}

func gtkEnv(display string) []string {
	return append(displayEnv(display), "GDK_BACKEND=x11", "NO_AT_BRIDGE=1")
}

// gtkRun runs a short-lived gtkclip.py mode and returns its trimmed stdout.
func gtkRun(t *testing.T, script, display string, timeout time.Duration, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", append([]string{script}, args...)...)
	cmd.Env = gtkEnv(display)
	out, err := cmd.Output()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		code = -1
	}
	return strings.TrimSpace(string(out)), code
}

// gtkOwn starts a GTK application that owns the clipboard (serving until the test ends).
func gtkOwn(t *testing.T, script, display, mode, file string) {
	t.Helper()
	args := []string{script, mode}
	if file != "-" {
		args = append(args, file)
	}
	cmd := exec.Command("python3", args...)
	cmd.Env = gtkEnv(display)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var errs lockedBuffer
	cmd.Stderr = &errs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	ready := make(chan struct{})
	go func() {
		buf := make([]byte, 16)
		n, _ := stdout.Read(buf)
		if strings.Contains(string(buf[:n]), "ready") {
			close(ready)
		}
	}()
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		t.Fatalf("the GTK application did not start: %s", errs.String())
	}
}

// noiseImagePNG makes a w x h RGB noise PNG (incompressible, so its size is predictable).
func noiseImagePNG(t *testing.T, w, h int, seed int64) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rand.New(rand.NewSource(seed)).Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestGTKApplicationsExchangeImagesAndTextThroughTwoDaemons(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	script := gtkScript(t)

	for name, extra := range map[string][]string{
		"inline":         {"-pull-threshold", "0"},
		"debounced pull": {"-pull-threshold", "1", "-pull-settle", "200ms"},
	} {
		extra := extra
		t.Run(name, func(t *testing.T) {
			p := startPairOn(t, "1024x768x24", extra...)
			dir := t.TempDir()

			// A ~2.9 MB noise image: large enough that GTK serves it by INCR.
			imgA := filepath.Join(dir, "a.png")
			if err := os.WriteFile(imgA, noiseImagePNG(t, 1000, 700, 1), 0o600); err != nil {
				t.Fatal(err)
			}
			want, code := gtkRun(t, script, p.displayA, 30*time.Second, "describe", imgA)
			if code != 0 || want == "" {
				t.Fatalf("describe failed (%d)", code)
			}

			// GTK application on A copies the image; a GTK application on B pastes it.
			gtkOwn(t, script, p.displayA, "copy-image", imgA)
			eventually(t, "a GTK application on B to paste A's image", 60*time.Second, func() bool {
				got, code := gtkRun(t, script, p.displayB, 20*time.Second, "paste-image")
				return code == 0 && got == want
			})

			// And the other direction, from a different image, produced on B.
			imgB := filepath.Join(dir, "b.png")
			if err := os.WriteFile(imgB, noiseImagePNG(t, 640, 480, 2), 0o600); err != nil {
				t.Fatal(err)
			}
			wantB, _ := gtkRun(t, script, p.displayB, 30*time.Second, "describe", imgB)
			gtkOwn(t, script, p.displayB, "copy-image", imgB)
			eventually(t, "a GTK application on A to paste B's image", 60*time.Second, func() bool {
				got, code := gtkRun(t, script, p.displayA, 20*time.Second, "paste-image")
				return code == 0 && got == wantB
			})

			// Text: non-ASCII, newlines, and a megabyte of it (INCR for text). No "\r": GTK itself rewrites
			// every CR and CRLF to LF when it serves text (observed with raw xclip against a GTK owner), so a
			// CRLF in the source would differ before ClipShare is involved. That is toolkit behaviour, not ours.
			text := "Grüße, 世界 🎉\nsecond line\n" + strings.Repeat("0123456789abcdef", 64*1024)
			txt := filepath.Join(dir, "t.txt")
			if err := os.WriteFile(txt, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte(text))
			gtkOwn(t, script, p.displayA, "copy-text", txt)
			eventually(t, "a GTK application on B to paste A's text", 60*time.Second, func() bool {
				got, code := gtkRun(t, script, p.displayB, 20*time.Second, "paste-text")
				return code == 0 && got == hex.EncodeToString(sum[:])
			})

			for who, l := range map[string]*lockedBuffer{"A": p.logsA, "B": p.logsB} {
				if strings.Contains(l.String(), "level=ERROR") {
					t.Errorf("%s logged errors:\n%s", who, l.String())
				}
			}
		})
	}
}

// Clipboard managers (GNOME's, CopyQ, Klipper) take ownership of the clipboard whenever something is copied and
// re-offer the same content. To ClipShare that is a new owner event for content it already has. If that were
// treated as a new copy, two machines each running a manager could pass the same item back and forth forever.
// gtkclip.py "manager" behaves like such a manager. After one user copy the traffic must STOP: the send count is
// sampled once everything has converged and again after a quiet period; a ping-pong would add sends every
// second, so the bound is not a timing coincidence.
func TestClipboardManagersDoNotCauseAPingPong(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	script := gtkScript(t)
	p := startPairOn(t, "1024x768x24", "-pull-threshold", "0")

	for _, display := range []string{p.displayA, p.displayB} {
		gtkOwn(t, script, display, "manager", "-")
	}

	sends := func() int {
		return strings.Count(p.logsA.String(), "sent encrypted clipboard item") + strings.Count(p.logsB.String(), "sent encrypted clipboard item")
	}

	before := sends()
	copyOnDisplay(t, p.displayA, "a copy made with managers running")
	eventually(t, "B to receive the copy", 30*time.Second, func() bool {
		return string(readOnDisplay(p.displayB, "UTF8_STRING")) == "a copy made with managers running"
	})

	time.Sleep(3 * time.Second) // let the managers' re-assertions settle
	atRest := sends()
	t.Logf("sends caused by the one copy: %d", atRest-before)
	// One copy needs one send (A to B). Allow one more for a manager's legitimate re-assertion; a ping-pong
	// shows up as dozens (45 with echo suppression disabled, measured).
	if atRest-before > 2 {
		t.Fatalf("one copy caused %d sends: the managers' re-assertions are being passed back and forth", atRest-before)
	}

	time.Sleep(15 * time.Second)
	if later := sends(); later != atRest {
		t.Fatalf("traffic did not stop: %d sends at rest, %d fifteen seconds later (a ping-pong between the managers)\nA:\n%s", atRest, later, p.logsA.String())
	}
}

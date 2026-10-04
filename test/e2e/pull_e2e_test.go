package e2e

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A pair of REAL daemons, each with the REAL xclip against its own private X server, finding each other
// over loopback discovery. Nothing here touches the ambient display.
type daemonPair struct {
	displayA, displayB string
	logsA, logsB       *lockedBuffer
	cmdA, cmdB         *exec.Cmd
}

func startPair(t *testing.T, extra ...string) *daemonPair {
	t.Helper()
	return startPairOn(t, "64x64x8", extra...)
}

// startPairOn is startPair with an explicit X screen ("1024x768x24" for toolkit applications).
func startPairOn(t *testing.T, screen string, extra ...string) *daemonPair {
	t.Helper()

	p := &daemonPair{displayA: privateXvfbScreen(t, screen), displayB: privateXvfbScreen(t, screen)}

	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(daemonPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ta, ua := freeTCPPort(t), freeUDPPort(t)
	tb, ub := freeTCPPort(t), freeUDPPort(t)

	start := func(display string, tcp, udp, peerUDP int) (*exec.Cmd, *lockedBuffer) {
		args := append([]string{
			"-listen", fmt.Sprintf("127.0.0.1:%d", tcp),
			"-bcast-listen", fmt.Sprintf("127.0.0.1:%d", udp),
			"-bcast", fmt.Sprintf("127.0.0.1:%d", peerUDP),
			"-password-file", pw, "-log-level", "debug",
		}, extra...)
		logs := &lockedBuffer{}
		cmd := exec.Command(bin, args...)
		cmd.Env = append(removeKeys(os.Environ(), "DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY", "HOME"), "DISPLAY="+display, "HOME="+t.TempDir())
		cmd.Stdout, cmd.Stderr = logs, logs
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		eventually(t, "a daemon to listen", 15*time.Second, func() bool {
			return strings.Contains(logs.String(), "listening on")
		})
		return cmd, logs
	}

	p.cmdA, p.logsA = start(p.displayA, ta, ua, ub)
	p.cmdB, p.logsB = start(p.displayB, tb, ub, ua)

	// Discovery is not logged, so prove it the only reliable way: a short text (always inline, below any
	// pull threshold the tests use) must cross in each direction before the test starts.
	copyOnDisplay(t, p.displayA, "warm-up from A")
	eventually(t, "A's warm-up to reach B", 30*time.Second, func() bool {
		return string(readOnDisplay(p.displayB, "UTF8_STRING")) == "warm-up from A"
	})
	copyOnDisplay(t, p.displayB, "warm-up from B")
	eventually(t, "B's warm-up to reach A", 30*time.Second, func() bool {
		return string(readOnDisplay(p.displayA, "UTF8_STRING")) == "warm-up from B"
	})

	return p
}

func displayEnv(display string) []string {
	return append(removeKeys(os.Environ(), "DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY"), "DISPLAY="+display)
}

func copyImageOnDisplay(t *testing.T, display string, data []byte) {
	t.Helper()
	cmd := exec.Command("xclip", "-selection", "clipboard", "-t", "image/png", "-i")
	cmd.Env = displayEnv(display)
	cmd.Stdin = bytes.NewReader(data)
	if err := cmd.Run(); err != nil {
		t.Fatalf("copy image: %v", err)
	}
}

func readOnDisplay(display, target string) []byte {
	cmd := exec.Command("xclip", "-selection", "clipboard", "-t", target, "-o")
	cmd.Env = displayEnv(display)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return out
}

// testPNG makes a deterministic image whose bytes differ for every seed.
func testPNG(t *testing.T, seed int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := 0; y < 96; y++ {
		for x := 0; x < 96; x++ {
			img.Set(x, y, color.RGBA{uint8(x*3 + seed), uint8(y*5 + seed*7), uint8(x ^ y ^ seed), 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Images cross between two machines in both directions, whether they travel inline or are announced and
// fetched. The bytes that arrive are exactly the bytes that were copied.
func TestImageRoundTripBetweenTwoDaemons(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}

	for name, extra := range map[string][]string{
		"inline":         {"-pull-threshold", "0"},
		"debounced pull": {"-pull-threshold", "1", "-pull-settle", "200ms"},
	} {
		extra := extra
		t.Run(name, func(t *testing.T) {
			p := startPair(t, extra...)
			servedA, servedB := strings.Count(p.logsA.String(), "served a fetch"), strings.Count(p.logsB.String(), "served a fetch")

			toB := testPNG(t, 1)
			copyImageOnDisplay(t, p.displayA, toB)
			eventually(t, "B to receive A's image", 30*time.Second, func() bool {
				return bytes.Equal(readOnDisplay(p.displayB, "image/png"), toB)
			})

			// The other direction, from the machine that just received one.
			toA := testPNG(t, 2)
			copyImageOnDisplay(t, p.displayB, toA)
			eventually(t, "A to receive B's image", 30*time.Second, func() bool {
				return bytes.Equal(readOnDisplay(p.displayA, "image/png"), toA)
			})

			if name == "debounced pull" {
				// "warm-up" texts are below the threshold of 1 byte? no: threshold 1 announces them too, so
				// compare against the count taken after the warm-up.
				if strings.Count(p.logsA.String(), "served a fetch") <= servedA || strings.Count(p.logsB.String(), "served a fetch") <= servedB {
					t.Errorf("a fetch was not served for each image: the pull path was not exercised")
				}
			}
		})
	}
}

func copyText(t *testing.T, display, text string) {
	t.Helper()
	copyOnDisplay(t, display, text)
}

// The point of debounced pull: several large items copied in quick succession cost ONE transfer.
func TestBurstOfLargeCopiesTransfersOnlyTheLast(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	p := startPair(t, "-pull-threshold", "100", "-pull-settle", "3s")

	var last string
	for i := 0; i < 4; i++ {
		last = fmt.Sprintf("burst item %d %s", i, strings.Repeat("x", 300))
		copyText(t, p.displayA, last)
		time.Sleep(150 * time.Millisecond) // well inside the settle delay
	}

	eventually(t, "B to receive the last item", 30*time.Second, func() bool {
		return string(readOnDisplay(p.displayB, "UTF8_STRING")) == last
	})

	if n := strings.Count(p.logsA.String(), "served a fetch"); n != 1 {
		t.Errorf("A served %d fetches for a burst of 4 copies, want exactly 1\n%s", n, p.logsA.String())
	}
	if strings.Contains(p.logsA.String(), "replaced or has expired") {
		t.Error("a receiver asked for an item that had been replaced: it fetched before the burst settled")
	}
	if strings.Contains(p.logsA.String(), "burst item") || strings.Contains(p.logsB.String(), "burst item") {
		t.Error("clipboard content appeared in the logs")
	}
}

// A sender that disappears between announcing and being asked must not hang or crash the receiver, and
// must leave its clipboard alone. The failure is reported.
func TestSenderDisappearingBeforeTheFetchIsReported(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	p := startPair(t, "-pull-threshold", "100", "-pull-settle", "3s")

	text := "announced then abandoned " + strings.Repeat("y", 300)
	copyText(t, p.displayA, text)

	eventually(t, "B to schedule the fetch", 30*time.Second, func() bool {
		return strings.Contains(p.logsB.String(), "event=scheduled")
	})
	if err := p.cmdA.Process.Signal(syscall.SIGKILL); err != nil { // before the settle delay ends
		t.Fatal(err)
	}

	eventually(t, "B to report the failed fetch", 30*time.Second, func() bool {
		return strings.Contains(p.logsB.String(), "could not fetch an announced clipboard item")
	})

	// B's clipboard is still what the warm-up left there.
	if got := string(readOnDisplay(p.displayB, "UTF8_STRING")); got != "warm-up from B" {
		t.Fatalf("B's clipboard is %q; it must be untouched by an item it never received", got)
	}
	if p.cmdB.ProcessState != nil {
		t.Fatal("B exited")
	}
}

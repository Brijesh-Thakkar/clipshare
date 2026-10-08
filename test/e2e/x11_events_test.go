package e2e

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// privateXvfb starts a throwaway X server and returns its display. Tests must never use the
// ambient $DISPLAY: on a desktop that is the real clipboard.
func privateXvfb(t *testing.T) string {
	t.Helper()
	return privateXvfbScreen(t, "64x64x8")
}

// privateXvfbScreen is privateXvfb with an explicit screen. Toolkit applications (GTK) need a real 24-bit visual.
func privateXvfbScreen(t *testing.T, screen string) string {
	t.Helper()

	missing := func(msg string) {
		if os.Getenv("CLIPSHARE_REQUIRE_X11") != "" {
			t.Fatalf("%s (CLIPSHARE_REQUIRE_X11 is set)", msg)
		}
		t.Skip(msg)
	}
	for _, tool := range []string{"Xvfb", "xclip"} {
		if _, err := exec.LookPath(tool); err != nil {
			missing(tool + " is not installed")
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	cmd := exec.Command("Xvfb", "-displayfd", "3", "-nolisten", "tcp", "-screen", "0", screen)
	cmd.ExtraFiles = []*os.File{w}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cannot start Xvfb: %v", err)
	}
	w.Close()

	got := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(r).ReadString('\n')
		got <- strings.TrimSpace(line)
	}()
	var n string
	select {
	case n = <-got:
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("Xvfb did not report a display")
	}
	if n == "" {
		t.Fatal("Xvfb failed to start")
	}

	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		_ = cmd.Wait()
		_ = os.Remove("/tmp/.X11-unix/X" + n)
		_ = os.Remove("/tmp/.X" + n + "-lock")
	})

	return ":" + n
}

// copyOnDisplay plays another application putting text on the private clipboard.
func copyOnDisplay(t *testing.T, display, text string) {
	t.Helper()
	cmd := exec.Command("xclip", "-selection", "clipboard", "-t", "UTF8_STRING", "-i")
	cmd.Env = append(removeKeys(os.Environ(), "DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY"), "DISPLAY="+display)
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		t.Fatalf("copy %q: %v", text, err)
	}
}

func removeKeys(env []string, keys ...string) []string {
	var out []string
outer:
	for _, kv := range env {
		for _, k := range keys {
			if strings.HasPrefix(kv, k+"=") {
				continue outer
			}
		}
		out = append(out, kv)
	}
	return out
}

// receiver is a genuine peer: it announces itself with signed beacons and decrypts what the
// daemon sends it.
type receiver struct {
	items chan string
}

func startReceiver(t *testing.T, daemonUDP int, cipher *clipcrypto.Cipher) *receiver {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	r := &receiver{items: make(chan string, 64)}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			msg, err := protocol.ReadMessage(c, protocol.MaxPayloadSize)
			c.Close()
			if err != nil {
				continue
			}
			item, _, _, err := wire.OpenItem(cipher, msg)
			if err != nil {
				continue
			}
			r.items <- string(item.Data)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	reg := discovery.NewRegistry("test-receiver", ln.Addr().String(),
		fmt.Sprintf("127.0.0.1:%d", freeUDPPort(t)), fmt.Sprintf("127.0.0.1:%d", daemonUDP))
	reg.SetAuthenticator(cipher.BeaconAuth())
	if err := reg.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reg.Close() })

	return r
}

func (r *receiver) next(t *testing.T, what string) string {
	t.Helper()
	select {
	case s := <-r.items:
		return s
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for: %s", what)
		return ""
	}
}

// startDaemonOnDisplay runs the REAL daemon with the REAL xclip against a private X server.
func startDaemonOnDisplay(t *testing.T, display string, extra ...string) (udp int, logs *lockedBuffer) {
	t.Helper()

	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(daemonPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	args := append([]string{
		"-listen", fmt.Sprintf("127.0.0.1:%d", tcp),
		"-bcast-listen", fmt.Sprintf("127.0.0.1:%d", udp),
		"-bcast", "127.0.0.1:9",
		"-password-file", pw, "-log-level", "debug",
	}, extra...)

	logs = &lockedBuffer{}
	cmd := exec.Command(bin, args...)
	// A private, empty HOME: no ~/.Xauthority and no ~/.config/clipshare/config.yaml of the developer's.
	cmd.Env = append(removeKeys(os.Environ(), "DISPLAY", "XAUTHORITY", "WAYLAND_DISPLAY", "HOME"), "DISPLAY="+display, "HOME="+t.TempDir())
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	eventually(t, "the daemon to listen", 15*time.Second, func() bool {
		return strings.Contains(logs.String(), "listening on")
	})

	return udp, logs
}

// With change events the daemon sees a second copy of IDENTICAL text and sends it again: the
// "re-copy" papercut is gone. (Real daemon, real xclip, real X server, genuine signed peer.)
func TestEventsSendAnIdenticalReCopy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	display := privateXvfb(t)
	udp, logs := startDaemonOnDisplay(t, display) // default: -clipboard-backend auto

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	peer := startReceiver(t, udp, cipher)

	copyOnDisplay(t, display, "the very same text")
	if got := peer.next(t, "the first copy"); got != "the very same text" {
		t.Fatalf("got %q", got)
	}

	// Two copies closer together than the repeat window count as one, by design; wait it out.
	time.Sleep(1300 * time.Millisecond)

	copyOnDisplay(t, display, "the very same text")
	if got := peer.next(t, "the IDENTICAL re-copy"); got != "the very same text" {
		t.Fatalf("got %q", got)
	}

	if strings.Contains(logs.String(), "polling instead") {
		t.Fatalf("this test is meant to exercise change events, but the daemon fell back to polling:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "the very same text") {
		t.Fatal("clipboard content appeared in the logs")
	}
}

// -clipboard-backend xclip selects polling and says so; "auto" (the default) selects change events
// and says so. The mode is logged precisely so it can be OBSERVED: an identical re-copy cannot be
// used to tell them apart from outside, because events deliberately coalesce rapid changes.
func TestBackendSettingSelectsTheDetectionMode(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}

	cases := []struct {
		name  string
		extra []string
		want  string
		not   string
	}{
		{"default is events", nil, "mode=events", "mode=polling"},
		{"explicit auto", []string{"-clipboard-backend", "auto"}, "mode=events", "mode=polling"},
		{"xclip polls", []string{"-clipboard-backend", "xclip", "-interval", "100ms"}, "mode=polling", "mode=events"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			display := privateXvfb(t)
			udp, logs := startDaemonOnDisplay(t, display, tc.extra...)

			cipher, err := clipcrypto.NewCipher(daemonPassword)
			if err != nil {
				t.Fatal(err)
			}
			peer := startReceiver(t, udp, cipher)

			// The mode is announced at startup, and the daemon works in that mode.
			eventually(t, "the detection mode to be logged", 10*time.Second, func() bool {
				return strings.Contains(logs.String(), tc.want)
			})
			copyOnDisplay(t, display, "works in this mode")
			if got := peer.next(t, "a copy in this mode"); got != "works in this mode" {
				t.Fatalf("got %q", got)
			}
			if strings.Contains(logs.String(), tc.not) {
				t.Fatalf("logged %q although %q was expected:\n%s", tc.not, tc.want, logs.String())
			}
		})
	}
}

// The X protocol library prints its own diagnostics straight to stderr ("XGB: Could not get authority info ..."), which
// showed up unlabelled in every daemon log and in the journal even though a missing ~/.Xauthority is normal (Xvfb, many
// setups). They are routed through the daemon's logger at DEBUG instead, so they are still available, labelled and
// levelled, but do not appear at the default level or as raw lines.
func TestXLibraryDiagnosticsAreRoutedThroughTheDaemonLogger(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	display := privateXvfb(t)
	_, logs := startDaemonOnDisplay(t, display) // debug level, empty HOME: there is no ~/.Xauthority

	eventually(t, "the daemon to start watching with events", 10*time.Second, func() bool {
		return strings.Contains(logs.String(), "mode=events")
	})

	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.HasPrefix(line, "XGB:") {
			t.Fatalf("a raw X library line reached the log: %q", line)
		}
	}
	if !strings.Contains(logs.String(), "level=DEBUG msg=xgb") {
		t.Fatalf("the X library's diagnostic is not available at debug level:\n%s", logs.String())
	}
}

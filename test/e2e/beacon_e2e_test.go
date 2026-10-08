package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A daemon that cannot send its discovery beacon is invisible to every peer. It used to say nothing: it ran, and synced with nobody. The real
// daemon runs here inside a network namespace with no usable network (bubblewrap --unshare-net: only a down loopback, no route), so the OS
// itself refuses the broadcast ("network is unreachable"), and the user must be told, once per interval rather than every 3 seconds.
// Needs bubblewrap with working user namespaces; skipped if it cannot run here (CLIPSHARE_REQUIRE_BWRAP=1 makes that a failure).
func TestADaemonWithNoNetworkSaysItCannotAnnounceItself(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	missing := func(why string) {
		if os.Getenv("CLIPSHARE_REQUIRE_BWRAP") != "" {
			t.Fatalf("%s (CLIPSHARE_REQUIRE_BWRAP is set)", why)
		}
		t.Skip(why)
	}
	if _, err := exec.LookPath("bwrap"); err != nil {
		missing("bubblewrap is not installed")
	}
	if out, err := exec.Command("bwrap", "--dev-bind", "/", "/", "--unshare-net", "true").CombinedOutput(); err != nil {
		missing("bubblewrap cannot create a network namespace here: " + strings.TrimSpace(string(out)))
	}

	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(daemonPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	logs := &lockedBuffer{}
	cmd := exec.Command("bwrap", "--die-with-parent", "--dev-bind", "/", "/", "--unshare-net", bin,
		"-listen", "127.0.0.1:19555", "-bcast-listen", ":19556", "-bcast", "255.255.255.255:19556",
		"-password-file", pw, "-log-level", "info")
	cmd.Env = append(os.Environ(), "DISPLAY=:fake")
	cmd.Stdout, cmd.Stderr = logs, logs
	// Its own process group: killing bwrap alone would leave the daemon running and holding the log pipe open, so Wait would never return.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })

	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String(), "cannot announce itself") {
		if time.Now().After(deadline) {
			t.Fatalf("the daemon never reported that it cannot announce itself:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "cannot announce itself") {
			line = l
		}
	}
	for _, want := range []string{"level=WARN", "broadcast=255.255.255.255:19556", "unreachable", "-bcast"} {
		if !strings.Contains(line, want) {
			t.Fatalf("the warning lacks %q: %s", want, line)
		}
	}

	// It repeats every 3 s while the fault lasts: after more beacon intervals the log must still hold exactly one such line.
	time.Sleep(7 * time.Second)
	if n := strings.Count(logs.String(), "cannot announce itself"); n != 1 {
		t.Fatalf("%d warnings after several beacon intervals, want 1 (throttled):\n%s", n, logs.String())
	}
	fmt.Fprintln(os.Stderr) // keep go test output tidy
}

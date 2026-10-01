package sdnotify

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// listen opens a unixgram socket like systemd's notify socket.
func listen(t *testing.T, name string) (addr string, recv func() string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	conn, err := net.ListenPacket("unixgram", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	return path, func() string {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 4096)
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			t.Fatalf("no notification received: %v", err)
		}
		return string(buf[:n])
	}
}

func TestNotifierSendsStates(t *testing.T) {
	addr, recv := listen(t, "notify")
	n := &Notifier{addr: addr}

	if err := n.Ready(); err != nil {
		t.Fatal(err)
	}
	if got := recv(); got != "READY=1" {
		t.Fatalf("got %q, want READY=1", got)
	}

	if err := n.Stopping(); err != nil {
		t.Fatal(err)
	}
	if got := recv(); got != "STOPPING=1" {
		t.Fatalf("got %q", got)
	}

	if err := n.Status("peers=2"); err != nil {
		t.Fatal(err)
	}
	if got := recv(); got != "STATUS=peers=2" {
		t.Fatalf("got %q", got)
	}
}

func TestStatusCannotInjectAnotherVariable(t *testing.T) {
	addr, recv := listen(t, "notify")
	n := &Notifier{addr: addr}

	// A newline would start a new VARIABLE in the notification protocol, so
	// text that came from anywhere else must not be able to send READY=1.
	if err := n.Status("ok\nREADY=1"); err != nil {
		t.Fatal(err)
	}
	if got := recv(); strings.Contains(got, "\n") {
		t.Fatalf("newline survived in %q", got)
	}
}

// Outside systemd (no NOTIFY_SOCKET) everything is a silent no-op.
func TestNoSocketIsANoOp(t *testing.T) {
	t.Setenv("NOTIFY_SOCKET", "")
	n := New()
	if n.Enabled() {
		t.Fatal("enabled without NOTIFY_SOCKET")
	}
	for _, err := range []error{n.Ready(), n.Stopping(), n.Status("x")} {
		if err != nil {
			t.Fatalf("no-op returned %v", err)
		}
	}

	var nilN *Notifier
	if err := nilN.Ready(); err != nil || nilN.Enabled() {
		t.Fatal("a nil Notifier must be a safe no-op")
	}
}

func TestNewReadsAndClearsTheEnvironment(t *testing.T) {
	addr, recv := listen(t, "notify")
	t.Setenv("NOTIFY_SOCKET", addr)

	n := New()
	if !n.Enabled() {
		t.Fatal("not enabled although NOTIFY_SOCKET is set")
	}
	// Children (xclip) must not inherit the socket and be able to spoof readiness.
	if v := os.Getenv("NOTIFY_SOCKET"); v != "" {
		t.Fatalf("NOTIFY_SOCKET still set for child processes: %q", v)
	}

	if err := n.Ready(); err != nil {
		t.Fatal(err)
	}
	if got := recv(); got != "READY=1" {
		t.Fatalf("got %q", got)
	}
}

func TestAbstractSocketAddress(t *testing.T) {
	name := "clipshare-sdnotify-test-" + time.Now().Format("150405.000000")
	conn, err := net.ListenPacket("unixgram", "\x00"+name)
	if err != nil {
		t.Skipf("abstract sockets unavailable: %v", err)
	}
	defer conn.Close()

	n := &Notifier{addr: "@" + name} // "@" is how NOTIFY_SOCKET spells an abstract address
	if err := n.Ready(); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 64)
	nr, _, err := conn.ReadFrom(buf)
	if err != nil || string(buf[:nr]) != "READY=1" {
		t.Fatalf("got %q err %v", buf[:nr], err)
	}
}

func TestInvalidAddressesAreRejectedNotDialled(t *testing.T) {
	for _, bad := range []string{"relative/path", "vsock:1:2", "tcp://127.0.0.1:1", "udp:127.0.0.1:1"} {
		t.Setenv("NOTIFY_SOCKET", bad)
		if New().Enabled() {
			t.Errorf("%q accepted as a notify socket", bad)
		}
	}
}

func TestSendFailureIsReportedNotFatal(t *testing.T) {
	n := &Notifier{addr: filepath.Join(t.TempDir(), "nobody-listens")}
	if err := n.Ready(); err == nil {
		t.Fatal("expected an error when nothing listens")
	}
}

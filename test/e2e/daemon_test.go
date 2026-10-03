package e2e

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
)

const (
	daemonPassword = "PASSWORD-SENTINEL-93f1"
	secretPayload  = "CLIPBOARD-SENTINEL-8842"
)

// lockedBuffer is a concurrency-safe io.Writer for capturing daemon logs.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func eventually(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestDaemonSurvivesHostileInput runs the REAL binary (with a fake xclip
// backed by a file) and attacks its TCP and UDP ports. It asserts the
// failure behaviour the project requires: nothing panics, the daemon stays
// alive and keeps working, replays are not re-applied, and neither
// clipboard contents nor the password ever reach the logs.
func TestDaemonSurvivesHostileInput(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}

	dir := t.TempDir()

	// Fake xclip: -o prints the file, -i stores stdin into it.
	clipFile := filepath.Join(dir, "clip")
	binDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\ncase \"$*\" in\n *\" -o\"*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; cat \"$FAKE_CLIP_FILE\" ;;\n *\" -i\"*) cat > \"$FAKE_CLIP_FILE\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(binDir, "xclip"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}

	pwFile := filepath.Join(dir, "pw")
	if err := os.WriteFile(pwFile, []byte(daemonPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	bin := buildDaemon(t, dir)

	tcpPort, udpPort := freeTCPPort(t), freeUDPPort(t)
	tcpAddr := fmt.Sprintf("127.0.0.1:%d", tcpPort)
	udpAddr := fmt.Sprintf("127.0.0.1:%d", udpPort)

	logs := &lockedBuffer{}
	cmd := exec.Command(bin,
		"-listen", tcpAddr,
		"-bcast-listen", udpAddr,
		"-bcast", "127.0.0.1:9",
		"-password-file", pwFile,
		"-interval", "50ms",
		// debug is the most verbose level: if nothing leaks here, nothing leaks.
		"-log-level", "debug",
	)
	cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "DISPLAY=:fake", "FAKE_CLIP_FILE="+clipFile)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
	}()

	eventually(t, "daemon to listen", 15*time.Second, func() bool {
		return strings.Contains(logs.String(), "listening on")
	})

	assertAlive := func(stage string) {
		t.Helper()
		select {
		case err := <-exited:
			t.Fatalf("daemon died after %s: %v\nlogs:\n%s", stage, err, logs.String())
		default:
		}
	}

	send := func(item clipboard.Item) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return transport.Send(ctx, tcpAddr, item)
	}

	clip := func() string {
		b, _ := os.ReadFile(clipFile)
		return string(b)
	}

	// The test peer, with the correct password.
	good, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	bad, err := clipcrypto.NewCipherWithParams("wrong-password", clipcrypto.Params{Time: 1, MemoryKiB: 64, Threads: 1})
	if err != nil {
		t.Fatal(err)
	}
	format := string(clipboard.FormatText)
	sender := clipcrypto.SenderID{9, 9, 9}

	// --- hostile TCP input -------------------------------------------------
	raw := func(b []byte, closeEarly bool) {
		c, err := net.Dial("tcp", tcpAddr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		_, _ = c.Write(b)
		if closeEarly {
			c.Close()
			return
		}
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		_, _ = c.Read(make([]byte, 1))
		c.Close()
	}
	var huge [5]byte
	binary.BigEndian.PutUint32(huge[:4], 0xFFFFFFFF)
	huge[4] = 1
	for _, b := range [][]byte{
		{},                               // connect + disconnect
		{0x00, 0x00},                     // truncated length
		{0, 0, 0, 0},                     // zero length
		{0, 0, 0, 1, 1},                  // zero-length payload (format only)
		{0, 0, 0, 9, 1, 'a', 'b'},        // disconnect mid-message
		huge[:],                          // 4 GiB claim
		[]byte("GET / HTTP/1.1\r\n\r\n"), // wrong protocol
	} {
		raw(b, true)
	}
	assertAlive("malformed TCP frames")

	// Well-formed frame, but encrypted with the WRONG password.
	wrong, _ := bad.Encrypt([]byte(secretPayload+"-wrong"), sender, format)
	if err := send(clipboard.Item{Data: wrong, Format: clipboard.FormatText}); err != nil {
		t.Fatalf("send: %v", err)
	}
	// Well-formed frame whose ciphertext is garbage.
	if err := send(clipboard.Item{Data: bytes.Repeat([]byte{0xAB}, 64), Format: clipboard.FormatText}); err != nil {
		t.Fatalf("send: %v", err)
	}
	// A v1-style peer (no version byte / older scheme).
	if err := send(clipboard.Item{Data: bytes.Repeat([]byte{0x01}, 40), Format: clipboard.FormatText}); err != nil {
		t.Fatalf("send: %v", err)
	}
	// Authentic message with an empty plaintext.
	empty, _ := good.Encrypt(nil, sender, format)
	if err := send(clipboard.Item{Data: empty, Format: clipboard.FormatText}); err != nil {
		t.Fatalf("send: %v", err)
	}

	// --- hostile UDP input ---------------------------------------------------
	u, err := net.Dial("udp", udpAddr)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range [][]byte{
		[]byte("garbage"), []byte(`{"id":"evil","addr":"127.0.0.1:1"}`),
		bytes.Repeat([]byte("A"), 60000), {}, []byte(`{"id":`),
	} {
		_, _ = u.Write(p)
	}
	u.Close()

	time.Sleep(200 * time.Millisecond)
	assertAlive("bad-password, garbage and malformed-beacon input")
	if got := clip(); got != "" {
		t.Fatalf("hostile input changed the clipboard: %q", got)
	}

	// --- the daemon still serves a legitimate peer ---------------------------
	legit, _ := good.Encrypt([]byte(secretPayload), sender, format)
	if err := send(clipboard.Item{Data: legit, Format: clipboard.FormatText}); err != nil {
		t.Fatalf("send legit: %v", err)
	}
	eventually(t, "legit message applied", 3*time.Second, func() bool { return clip() == secretPayload })

	// --- replay: same captured bytes again must NOT be re-applied -------------
	if err := os.WriteFile(clipFile, []byte("user copied something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if err := send(clipboard.Item{Data: legit, Format: clipboard.FormatText}); err != nil {
		t.Fatalf("send replay: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	if got := clip(); got != "user copied something else" {
		t.Fatalf("REPLAY SUCCEEDED: clipboard overwritten with %q", got)
	}
	assertAlive("replay")

	// --- clean shutdown --------------------------------------------------------
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit on SIGTERM")
	}

	out := logs.String()
	t.Logf("daemon logs:\n%s", out)
	for _, forbidden := range []string{secretPayload, daemonPassword, "panic", "goroutine "} {
		if strings.Contains(out, forbidden) {
			t.Errorf("logs contain %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "clipshare stopped") {
		t.Errorf("no clean-shutdown line in logs:\n%s", out)
	}
	if !strings.Contains(out, "rejected") {
		t.Errorf("rejections were not logged:\n%s", out)
	}
}

// fakeXclipEnv returns an environment in which the daemon's prerequisites are
// satisfied without a real X server: DISPLAY is set and PATH starts with a
// directory holding a do-nothing xclip. Extra KEY=VALUE pairs are appended.
func fakeXclipEnv(t *testing.T, extra ...string) []string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "xclip"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "DISPLAY=:fake")
	return append(env, extra...)
}

func buildDaemon(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "clipshare")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/clipshare").CombinedOutput(); err != nil {
		t.Fatalf("build daemon: %v\n%s", err, out)
	}
	return bin
}

// A daemon that refuses to start must say why at EVERY log level. (Regression:
// routing the std logger through slog at INFO made `-log-level warn|error`
// swallow fatal startup errors, leaving a silent exit status 1.)
func TestFatalStartupErrorsAreVisibleAtEveryLogLevel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	bin := buildDaemon(t, t.TempDir())

	for _, level := range []string{"debug", "info", "warn", "error"} {
		cmd := exec.Command(bin, "-log-level", level) // no password source
		cmd.Env = fakeXclipEnv(t, "HOME="+t.TempDir(), "XDG_CONFIG_HOME=")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("level %s: daemon started without a password", level)
		}
		// Configuration errors exit 78 (EX_CONFIG) so a service manager can
		// refuse to restart-loop on something only a human can fix.
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 78 {
			t.Errorf("level %s: exit status = %v, want 78 (EX_CONFIG)", level, err)
		}
		if !strings.Contains(string(out), "password is required") {
			t.Errorf("level %s: fatal error not shown; output %q", level, out)
		}
	}
}

// Runtime failures (here: the TCP port is already taken) must NOT use the
// config exit status: they can be transient, so the service manager should be
// allowed to restart the daemon.
func TestRuntimeStartupFailureIsRetryable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)

	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("some-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	taken := l.Addr().String()

	cmd := exec.Command(bin, "-listen", taken, "-password-file", pw)
	cmd.Env = fakeXclipEnv(t, "HOME="+t.TempDir(), "XDG_CONFIG_HOME=")
	out, err := cmd.CombinedOutput()

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("daemon should have failed to start, got err=%v output=%s", err, out)
	}
	if ee.ExitCode() != 1 {
		t.Fatalf("exit status = %d, want 1 (retryable runtime failure)", ee.ExitCode())
	}
	if !strings.Contains(string(out), "failed to start TCP server") {
		t.Fatalf("reason not shown: %s", out)
	}
}

// Under systemd (JOURNAL_STREAM set) every line must carry a syslog priority
// prefix and no timestamp, so journalctl can filter by level.
func TestDaemonLogsCarryJournaldPriorities(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	bin := buildDaemon(t, t.TempDir())

	cmd := exec.Command(bin) // no password: fails with an ERROR line
	cmd.Env = fakeXclipEnv(t, "JOURNAL_STREAM=8:12345", "HOME="+t.TempDir(), "XDG_CONFIG_HOME=")
	out, _ := cmd.CombinedOutput()

	line := strings.TrimSpace(string(out))
	if !strings.HasPrefix(line, "<3>") {
		t.Fatalf("error line lacks the <3> (err) priority prefix: %q", line)
	}
	if strings.Contains(line, "time=") {
		t.Fatalf("journald adds timestamps itself: %q", line)
	}
	if !strings.Contains(line, "password is required") {
		t.Fatalf("message missing: %q", line)
	}
}

// Without a display the daemon must refuse to start with a clear, non-retryable
// error instead of starting and silently failing every clipboard poll.
func TestMissingDisplayOrXclipIsAConfigError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte("some-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string]struct {
		env  []string
		want string
	}{
		"no DISPLAY": {[]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, "import-environment"},
		"no xclip":   {[]string{"PATH=/nonexistent", "DISPLAY=:0", "HOME=" + t.TempDir()}, "xclip was not found"},
	}
	for name, tc := range cases {
		cmd := exec.Command(bin, "-password-file", pw)
		cmd.Env = tc.env
		out, err := cmd.CombinedOutput()

		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 78 {
			t.Errorf("%s: exit = %v, want 78", name, err)
		}
		if !strings.Contains(string(out), tc.want) {
			t.Errorf("%s: output %q lacks %q", name, out, tc.want)
		}
	}
}

// startLoopbackDaemon runs a real daemon on loopback with a file-backed fake
// xclip. tcp/udp are its ports; peerUDP is the discovery port it announces to.
type loopbackNode struct {
	cmd      *exec.Cmd
	clipFile string
	logs     *lockedBuffer
}

func startLoopbackNode(t *testing.T, bin, dir, name string, tcp, udp, peerUDP int) *loopbackNode {
	t.Helper()
	return startLoopbackNodeEnv(t, bin, dir, name, tcp, udp, peerUDP)
}

func startLoopbackNodeEnv(t *testing.T, bin, dir, name string, tcp, udp, peerUDP int, extraEnv ...string) *loopbackNode {
	t.Helper()

	binDir := filepath.Join(dir, name+"-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\ncase \"$*\" in\n *\" -o\"*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; cat \"$FAKE_CLIP_FILE\" ;;\n *\" -i\"*) cat > \"$FAKE_CLIP_FILE.tmp\" && mv \"$FAKE_CLIP_FILE.tmp\" \"$FAKE_CLIP_FILE\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(binDir, "xclip"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(daemonPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	n := &loopbackNode{clipFile: filepath.Join(dir, name+"-clip"), logs: &lockedBuffer{}}
	n.cmd = exec.Command(bin,
		"-listen", fmt.Sprintf("127.0.0.1:%d", tcp),
		"-bcast-listen", fmt.Sprintf("127.0.0.1:%d", udp),
		"-bcast", fmt.Sprintf("127.0.0.1:%d", peerUDP),
		"-password-file", pw, "-interval", "50ms", "-log-level", "debug",
	)
	n.cmd.Env = append(os.Environ(), "PATH="+binDir+":"+os.Getenv("PATH"), "DISPLAY=:fake", "FAKE_CLIP_FILE="+n.clipFile)
	n.cmd.Env = append(n.cmd.Env, extraEnv...)
	n.cmd.Stdout, n.cmd.Stderr = n.logs, n.logs
	if err := n.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = n.cmd.Process.Kill(); _ = n.cmd.Wait() })

	eventually(t, name+" to listen", 15*time.Second, func() bool {
		return strings.Contains(n.logs.String(), "listening on")
	})
	return n
}

func (n *loopbackNode) setClip(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(n.clipFile+".new", []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(n.clipFile+".new", n.clipFile); err != nil {
		t.Fatal(err)
	}
}

func (n *loopbackNode) clip() string { b, _ := os.ReadFile(n.clipFile); return string(b) }

// The user-facing bug: a copy made BEFORE any peer has been discovered used to
// be recorded as "seen", find no peers, and be dropped forever. Here A copies
// while alone, and only then does B come up; B must still receive the item.
func TestCopyMadeBeforeDiscoveryIsDeliveredWhenAPeerAppears(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)

	ta, ua := freeTCPPort(t), freeUDPPort(t)
	tb, ub := freeTCPPort(t), freeUDPPort(t)

	a := startLoopbackNode(t, bin, dir, "a", ta, ua, ub)

	const token = "copied-before-any-peer-existed"
	a.setClip(t, token)

	// Make sure A has actually looked at its clipboard while alone.
	eventually(t, "A to observe the copy with no peers", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "no peer") || strings.Contains(a.logs.String(), "holding")
	})

	b := startLoopbackNode(t, bin, dir, "b", tb, ub, ua)

	eventually(t, "the early copy to reach B after discovery", 20*time.Second, func() bool {
		return b.clip() == token
	})
	if strings.Contains(a.logs.String(), token) || strings.Contains(b.logs.String(), token) {
		t.Fatal("clipboard content appeared in a log")
	}
}

// fakeSystemd is a unixgram socket standing in for systemd's $NOTIFY_SOCKET.
//
// It has NO background reader. A datagram sent with sendto() to a unix socket
// is queued before the sender's call returns, so once the daemon process has
// exited (or has been seen to do something after sending), everything it ever
// sent is already in the queue and drain() reads all of it. That makes "the
// daemon never sent READY" a statement about a COMPLETE queue, not about how
// long a goroutine happened to have to run.
type fakeSystemd struct {
	path string
	conn net.PacketConn
	mu   sync.Mutex
	msgs []string
}

func newFakeSystemd(t *testing.T) *fakeSystemd {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notify")
	c, err := net.ListenPacket("unixgram", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &fakeSystemd{path: path, conn: c}
}

// drain moves every queued datagram into msgs. The short deadline only ends the
// loop once the queue is empty; it is not what decides whether a datagram exists.
func (f *fakeSystemd) drain() {
	f.mu.Lock()
	defer f.mu.Unlock()

	buf := make([]byte, 4096)
	for {
		_ = f.conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		n, _, err := f.conn.ReadFrom(buf)
		if err != nil {
			return
		}
		f.msgs = append(f.msgs, string(buf[:n]))
	}
}

func (f *fakeSystemd) has(msg string) bool {
	f.drain()

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.msgs {
		for _, line := range strings.Split(m, "\n") {
			if line == msg {
				return true
			}
		}
	}
	return false
}

func (f *fakeSystemd) all() []string {
	f.drain()

	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.msgs...)
}

// With Type=notify systemd waits for READY=1, so it must be sent only once the
// daemon is genuinely serving (not at process start), and STOPPING=1 on shutdown.
func TestDaemonSendsReadinessNotifications(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	sd := newFakeSystemd(t)

	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	n := startLoopbackNodeEnv(t, bin, dir, "a", tcp, udp, freeUDPPort(t), "NOTIFY_SOCKET="+sd.path)

	eventually(t, "READY=1", 10*time.Second, func() bool { return sd.has("READY=1") })

	// READY must mean "actually accepting connections".
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", tcp), 2*time.Second)
	if err != nil {
		t.Fatalf("READY=1 was sent but the daemon is not accepting connections: %v", err)
	}
	c.Close()

	if os.Getenv("NOTIFY_SOCKET") != "" {
		t.Fatal("test environment leaked NOTIFY_SOCKET")
	}

	_ = n.cmd.Process.Signal(syscall.SIGTERM)
	eventually(t, "STOPPING=1", 10*time.Second, func() bool { return sd.has("STOPPING=1") })
}

// A daemon that fails to start must never claim to be ready.
func TestFailedStartupNeverSendsReady(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	sd := newFakeSystemd(t)

	cmd := exec.Command(bin) // no password source: exits 78
	cmd.Env = fakeXclipEnv(t, "NOTIFY_SOCKET="+sd.path, "HOME="+t.TempDir(), "XDG_CONFIG_HOME=")
	out, err := cmd.CombinedOutput()

	// Positive facts first: the daemon really did run, fail and exit with the
	// config status, and said why. Only then is the (complete) queue inspected.
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 78 {
		t.Fatalf("expected the daemon to fail with status 78, got %v", err)
	}
	if !strings.Contains(string(out), "password is required") {
		t.Fatalf("the daemon did not fail for the expected reason: %q", out)
	}

	if sd.has("READY=1") {
		t.Fatalf("a daemon that failed to start sent READY=1: %q", sd.all())
	}
}

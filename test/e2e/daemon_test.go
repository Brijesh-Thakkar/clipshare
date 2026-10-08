package e2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	"github.com/Brijesh-Thakkar/clipshare/pkg/discovery"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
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
	fake := "#!/bin/sh\ncase \"$*\" in\n *TARGETS*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; echo UTF8_STRING ;;\n *TARGETS*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; echo UTF8_STRING ;;\n *\" -o\"*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; cat \"$FAKE_CLIP_FILE\" ;;\n *\" -i\"*) cat > \"$FAKE_CLIP_FILE\" ;;\nesac\n"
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

	send := func(msg protocol.Message) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return transport.Send(ctx, tcpAddr, msg)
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
	sender := clipcrypto.SenderID{9, 9, 9}

	// Everything below waits for OBSERVED EVENTS in the daemon's log, never for a
	// fixed time. An assertion of absence ("the clipboard was not changed") is only
	// meaningful after the input has been seen to be processed and rejected, so each
	// hostile input has a barrier: the next one is not sent until its outcome has
	// been logged.
	count := func(sub string) int { return strings.Count(logs.String(), sub) }
	const (
		logDropped  = "dropped invalid frame"                       // transport: malformed/oversized/short frame
		logIncompat = "dropped a message from an incompatible peer" // transport: pre-v3 / other-version peer (WARN)
		logRejects  = "rejected incoming clipboard message"         // crypto: bad password/version/replay/stale
		logApplyEr  = "failed to apply remote clipboard item"       // authentic, but the clipboard refused it
		logReplay   = "replayed message rejected"                   // crypto: ErrReplay
		logSending  = "sending encrypted clipboard item"            // dispatcher reached a peer
		logTooBig   = "larger than this node accepts"               // transport: an over-limit frame (WARN, throttled; was a silent debug drop)
	)
	outcomes := func() int {
		return count(logDropped) + count(logIncompat) + count(logRejects) + count(logApplyEr) + count(logTooBig)
	}
	processed := 0
	barrier := func(what string) {
		t.Helper()
		processed++
		want := processed
		eventually(t, "the daemon to process and report: "+what, 10*time.Second, func() bool { return outcomes() >= want })
		assertAlive(what)
	}

	// --- hostile TCP input -------------------------------------------------
	hdr := func(h protocol.Header) []byte {
		h.Version = protocol.Version
		return h.Bytes()
	}
	clipHdr := func(length uint32) protocol.Header {
		return protocol.Header{Type: protocol.TypeClip, Format: protocol.FormatText, Length: length}
	}
	legacy := append([]byte{0, 0, 0, 40, 1}, bytes.Repeat([]byte{0x01}, 40)...) // an old (pre-v3) peer's frame

	for i, b := range [][]byte{
		{},                                // connect + disconnect            -> dropped frame
		{0x00, 0x00},                      // truncated header                -> dropped frame
		{0, 0, 0, 0},                      // truncated header                -> dropped frame
		hdr(clipHdr(0)),                   // valid message, empty body       -> reaches crypto, rejected
		append(hdr(clipHdr(9)), 'a', 'b'), // disconnect mid-message          -> dropped frame
		hdr(clipHdr(0xFFFFFFFF)),          // 4 GiB claim                     -> dropped frame
		[]byte("GET / HTTP/1.1\r\n\r\n"),  // wrong protocol                  -> dropped frame
		legacy,                            // pre-v3 peer                     -> dropped frame (told to upgrade)
	} {
		c, err := net.Dial("tcp", tcpAddr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		_, _ = c.Write(b)
		c.Close()
		barrier(fmt.Sprintf("malformed TCP input #%d", i))
	}

	// Well-formed messages that must fail in the crypto layer.
	wrong, err := wire.SealItem(bad, sender, clipboard.Item{Data: []byte(secretPayload + "-wrong"), Format: clipboard.FormatText}, wire.CopyNow()) // WRONG password
	if err != nil {
		t.Fatal(err)
	}
	genuine, err := wire.SealItem(good, sender, clipboard.Item{Data: []byte(secretPayload + "-relabel"), Format: clipboard.FormatText}, wire.CopyNow())
	if err != nil {
		t.Fatal(err)
	}
	relabelled := genuine
	relabelled.Header.Format = protocol.FormatPNG // an attacker relabels a text clip as an image
	for name, msg := range map[string]protocol.Message{
		"wrong-password message": wrong,
		"garbage ciphertext":     {Header: clipHdr(64), Body: bytes.Repeat([]byte{0xAB}, 64)},
		"relabelled header":      relabelled,
	} {
		if err := send(msg); err != nil {
			t.Fatalf("send %s: %v", name, err)
		}
		barrier(name)
	}

	// Authentic message with an empty plaintext: authenticates, then the clipboard refuses it.
	empty, err := wire.SealItem(good, sender, clipboard.Item{Data: nil, Format: clipboard.FormatText}, wire.CopyNow())
	if err != nil {
		t.Fatal(err)
	}
	if err := send(empty); err != nil {
		t.Fatalf("send: %v", err)
	}
	barrier("authentic empty message")

	// Every input was processed; now the absences mean something. Exactly 7 inputs were
	// malformed at the framing level, 4 messages were rejected by crypto (the empty-body
	// one, the wrong password, the garbage and the relabelled header), and the empty
	// authentic one failed to apply.
	// Five stay quiet debug drops; the sixth, the 4 GiB claim, is now an over-limit WARN (it used to be a silent debug drop).
	if got := count(logDropped); got != 5 {
		t.Fatalf("dropped-frame events = %d, want 5", got)
	}
	if got := count(logTooBig); got != 1 {
		t.Fatalf("over-limit warnings = %d, want 1 (the 4 GiB claim)", got)
	}
	if got := count(logIncompat); got != 1 {
		t.Fatalf("incompatible-peer warnings = %d, want 1 (the pre-v3 frame)", got)
	}
	if got := count(logRejects); got != 4 {
		t.Fatalf("crypto rejections = %d, want 4", got)
	}
	if got := count(logApplyEr); got != 1 {
		t.Fatalf("apply failures = %d, want 1", got)
	}
	// The pre-v3 peer was told what to do about it, not just dropped.
	if !strings.Contains(logs.String(), "upgrade") {
		t.Fatalf("a pre-v3 peer's frame was dropped without telling the operator to upgrade:\n%s", logs.String())
	}
	if got := clip(); got != "" {
		t.Fatalf("hostile input changed the clipboard: %q", got)
	}

	// --- hostile UDP input, then a GENUINE peer as an ordering barrier ---------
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

	// A real, correctly signed peer starts announcing only AFTER the hostile datagrams
	// were sent. The daemon reads one UDP socket in order, so it can register this peer
	// only after it has processed every hostile datagram before it.
	peerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer peerLn.Close()
	peerGot := make(chan struct{}, 8)
	go func() {
		for {
			c, err := peerLn.Accept()
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, c)
			c.Close()
			peerGot <- struct{}{}
		}
	}()

	peerCtx, stopPeer := context.WithCancel(context.Background())
	defer stopPeer()
	peerReg := discovery.NewRegistry("genuine-test-peer", peerLn.Addr().String(),
		fmt.Sprintf("127.0.0.1:%d", freeUDPPort(t)), udpAddr)
	peerReg.SetAuthenticator(good.BeaconAuth())
	if err := peerReg.Start(peerCtx); err != nil {
		t.Fatal(err)
	}
	defer peerReg.Close()

	// Prove the genuine peer was registered: a local copy is now sent to exactly ONE peer.
	// Had any forged beacon (127.0.0.1:1, unsigned) been accepted it would say peers=2.
	if err := os.WriteFile(clipFile, []byte("local copy to trigger a send"), 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the daemon to send to the genuine peer", 15*time.Second, func() bool {
		return count(logSending) >= 1
	})
	select {
	case <-peerGot:
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon never connected to the genuine peer")
	}
	sawOne := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, logSending) {
			continue
		}
		sawOne = sawOne || strings.Contains(line, "peers=1")
		if strings.Contains(line, "peers=2") {
			t.Fatalf("a forged beacon was registered as a second peer: %s", line)
		}
	}
	if !sawOne {
		t.Fatalf("expected a send to exactly one peer; logs:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "peer=127.0.0.1:1 ") {
		t.Fatalf("the daemon tried to send to the forged peer 127.0.0.1:1")
	}
	assertAlive("hostile UDP input")

	// --- the daemon still serves a legitimate peer ---------------------------
	legit, err := wire.SealItem(good, sender, clipboard.Item{Data: []byte(secretPayload), Format: clipboard.FormatText}, wire.CopyNow())
	if err != nil {
		t.Fatal(err)
	}
	if err := send(legit); err != nil {
		t.Fatalf("send legit: %v", err)
	}
	eventually(t, "legit message applied", 3*time.Second, func() bool { return clip() == secretPayload })

	// --- replay: the same captured bytes again must NOT be re-applied ---------
	// 1. A local copy, observed by the daemon's watcher (it sends it to the peer), so the
	//    daemon's own state is "the user copied something else".
	const userCopy = "user copied something else"
	sendsBefore := count(logSending)
	if err := os.WriteFile(clipFile, []byte(userCopy), 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the daemon to notice the user's new copy", 10*time.Second, func() bool {
		return count(logSending) > sendsBefore
	})

	// 2. Deliver the captured frame again and wait for the daemon to REPORT the replay
	//    rejection. Only that observed event proves the frame was processed and refused;
	//    a fixed sleep followed by "the clipboard is unchanged" would also pass if the
	//    frame had not been looked at yet.
	replaysBefore := count(logReplay)
	if err := send(legit); err != nil {
		t.Fatalf("send replay: %v", err)
	}
	eventually(t, "the replayed frame to be rejected", 10*time.Second, func() bool {
		return count(logReplay) > replaysBefore
	})
	if got := clip(); got != userCopy {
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
	return startLoopbackNodeLevel(t, bin, dir, name, "debug", tcp, udp, peerUDP, extraEnv...)
}

// startLoopbackNodeLevel is startLoopbackNode with an explicit -log-level.
func startLoopbackNodeLevel(t *testing.T, bin, dir, name, level string, tcp, udp, peerUDP int, extraEnv ...string) *loopbackNode {
	t.Helper()
	return startLoopbackNodeWith(t, bin, dir, name, level, nil, tcp, udp, peerUDP, extraEnv...)
}

// startLoopbackNodeFlags is startLoopbackNode with extra daemon flags.
func startLoopbackNodeFlags(t *testing.T, bin, dir, name string, tcp, udp, peerUDP int, flags ...string) *loopbackNode {
	t.Helper()
	return startLoopbackNodeWith(t, bin, dir, name, "debug", flags, tcp, udp, peerUDP)
}

func startLoopbackNodeWith(t *testing.T, bin, dir, name, level string, flags []string, tcp, udp, peerUDP int, extraEnv ...string) *loopbackNode {
	t.Helper()

	binDir := filepath.Join(dir, name+"-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\ncase \"$*\" in\n *TARGETS*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; echo UTF8_STRING ;;\n *TARGETS*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; echo UTF8_STRING ;;\n *\" -o\"*) [ -s \"$FAKE_CLIP_FILE\" ] || exit 1; d=\"$(cat \"$FAKE_CLIP_FILE\")\"; sleep ${FAKE_READ_DELAY:-0}; printf %s \"$d\" ;;\n *\" -i\"*) cat > \"$FAKE_CLIP_FILE.tmp\" && mv \"$FAKE_CLIP_FILE.tmp\" \"$FAKE_CLIP_FILE\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(binDir, "xclip"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	pw := filepath.Join(dir, "pw")
	if err := os.WriteFile(pw, []byte(daemonPassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	n := &loopbackNode{clipFile: filepath.Join(dir, name+"-clip"), logs: &lockedBuffer{}}
	args := []string{
		"-listen", fmt.Sprintf("127.0.0.1:%d", tcp),
		"-bcast-listen", fmt.Sprintf("127.0.0.1:%d", udp),
		"-bcast", fmt.Sprintf("127.0.0.1:%d", peerUDP),
		"-password-file", pw, "-interval", "50ms", "-log-level", level,
	}
	n.cmd = exec.Command(bin, append(args, flags...)...)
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

// A peer that predates protocol v3 can never sync with this build. The operator must be
// told, with an actionable message, at the default (info) log level, not only at debug.
// The beacon is authentic (it needs the password to produce), so the message is trustworthy.
func TestPreV3PeerAnnouncementIsReportedAtInfoLevel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)

	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	// Run at the DEFAULT level: the report must reach an operator who never turned debug on.
	n := startLoopbackNodeLevel(t, bin, dir, "a", "info", tcp, udp, freeUDPPort(t))

	good, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	auth := good.LegacyBeaconAuth() // a v2 peer signed with the v2-labelled beacon key

	// Exactly what a v2 daemon broadcast: no "proto" field, signed over the v2 input.
	ts := time.Now().Unix()
	input := fmt.Sprintf("clipshare-beacon-v2|%d:%s|%d:%s|%d", len("old-peer"), "old-peer", len("127.0.0.1:7000"), "127.0.0.1:7000", ts)
	mac := hex.EncodeToString(auth.Sign([]byte(input)))
	beacon := fmt.Sprintf(`{"id":"old-peer","addr":"127.0.0.1:7000","ts":%d,"mac":"%s"}`, ts, mac)

	u, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", udp))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	_, _ = u.Write([]byte(beacon))

	eventually(t, "the daemon to report the old peer", 10*time.Second, func() bool {
		return strings.Contains(n.logs.String(), "cannot sync with this node")
	})
	out := n.logs.String()
	for _, want := range []string{"OLDER", "upgrade", "127.0.0.1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("report lacks %q:\n%s", want, out)
		}
	}
}

// Two machines whose users copy at the same moment must END UP WITH THE SAME CLIPBOARD, whichever
// copy each daemon happens to see first. (Two real daemons, loopback, stub xclip; the engine's unit
// tests prove WHICH copy wins; this proves the assembled system converges.)
func TestSimultaneousCopiesConvergeAcrossTwoDaemons(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)

	ta, ua := freeTCPPort(t), freeUDPPort(t)
	tb, ub := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", ta, ua, ub)
	b := startLoopbackNode(t, bin, dir, "b", tb, ub, ua)

	// Wait until the two have found each other, observed by a copy actually crossing.
	a.setClip(t, "warm-up")
	eventually(t, "discovery (the warm-up copy to reach B)", 20*time.Second, func() bool { return b.clip() == "warm-up" })

	for round := 0; round < 5; round++ {
		a.setClip(t, fmt.Sprintf("round %d from A", round))
		b.setClip(t, fmt.Sprintf("round %d from B", round))

		eventually(t, fmt.Sprintf("round %d: both clipboards to agree", round), 15*time.Second, func() bool {
			ca, cb := a.clip(), b.clip()
			return ca == cb && strings.HasPrefix(ca, fmt.Sprintf("round %d from", round))
		})

		// And it stays that way: a later copy still propagates normally (no stuck state).
		a.setClip(t, fmt.Sprintf("round %d follow-up", round))
		eventually(t, fmt.Sprintf("round %d: a later copy to propagate", round), 15*time.Second, func() bool {
			return b.clip() == fmt.Sprintf("round %d follow-up", round) && a.clip() == b.clip()
		})
	}

	for _, n := range []*loopbackNode{a, b} {
		if strings.Contains(n.logs.String(), "round ") {
			t.Fatal("clipboard content appeared in a log")
		}
	}
}

// A DETERMINISTIC crossing of two conflicting copies. The daemons start unaware of each other (their
// beacons go nowhere). B's user copies first, A's user copies later; each daemon holds its item because
// it has no peer. Then the test introduces them with genuine signed beacons, so the two held items cross
// on the wire at the same moment: B sends its OLDER copy to A while A sends its NEWER copy to B.
//
// With conflict resolution both machines end with the newer copy. Without it they would simply swap
// (A gets B's old item, B gets A's new one) and never agree. This is the case the random test above hits
// only about 1% of the time, because independent polling phases usually let one copy win outright.
func TestOlderAndNewerCopiesCrossingOnTheWireResolveToTheNewer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)

	ta, ua := freeTCPPort(t), freeUDPPort(t)
	tb, ub := freeTCPPort(t), freeUDPPort(t)
	nowhere := freeUDPPort(t) // nobody listens: neither daemon can find the other yet

	a := startLoopbackNode(t, bin, dir, "a", ta, ua, nowhere)
	b := startLoopbackNode(t, bin, dir, "b", tb, ub, nowhere)

	b.setClip(t, "the OLDER copy, made on B")
	eventually(t, "B to hold its copy (no peer yet)", 10*time.Second, func() bool {
		return strings.Contains(b.logs.String(), "holding clipboard item")
	})

	time.Sleep(400 * time.Millisecond) // real elapsed time between the two copies, far above the clock resolution

	a.setClip(t, "the NEWER copy, made on A")
	eventually(t, "A to hold its copy (no peer yet)", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "holding clipboard item")
	})

	// Introduce them: genuine signed beacons, each daemon told about the other's TCP address.
	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, intro := range []struct {
		id      string
		tcp     int // the address being announced
		toUDP   int // the daemon being told
		display string
	}{
		{"fake-b", tb, ua, "to A about B"},
		{"fake-a", ta, ub, "to B about A"},
	} {
		reg := discovery.NewRegistry(intro.id, fmt.Sprintf("127.0.0.1:%d", intro.tcp),
			fmt.Sprintf("127.0.0.1:%d", freeUDPPort(t)), fmt.Sprintf("127.0.0.1:%d", intro.toUDP))
		reg.SetAuthenticator(cipher.BeaconAuth())
		if err := reg.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer reg.Close()
	}

	eventually(t, "both machines to agree", 20*time.Second, func() bool {
		return a.clip() == b.clip() && a.clip() != ""
	})

	const want = "the NEWER copy, made on A"
	if a.clip() != want || b.clip() != want {
		t.Fatalf("A has %q, B has %q; both should have the newer copy", a.clip(), b.clip())
	}

	// B said so: it received A's newer item and applied it; A received B's older item and kept its own.
	eventually(t, "A to report keeping its newer copy", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "kept a newer copy")
	})
}

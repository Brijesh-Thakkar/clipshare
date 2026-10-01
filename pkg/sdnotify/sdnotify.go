// Package sdnotify implements the small part of systemd's notification
// protocol (sd_notify(3)) that a Type=notify service needs, using only the
// standard library.
//
// The protocol: if $NOTIFY_SOCKET names a unix datagram socket, the service
// writes newline-separated KEY=VALUE assignments to it as a single datagram,
// for example "READY=1". Outside systemd the variable is unset and every call
// here is a silent no-op, so the daemon behaves identically when run by hand.
package sdnotify

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// Notifier sends state notifications to systemd. The zero value and a nil
// *Notifier are valid and do nothing.
type Notifier struct {
	addr string // filesystem path, or "@name" for an abstract socket; "" disables
}

// New reads $NOTIFY_SOCKET and then REMOVES it from the environment, as
// sd_notify(unset_environment=1) does: child processes such as xclip must not
// inherit the socket, because with NotifyAccess=all they could otherwise send
// state changes (including READY=1) on the daemon's behalf.
//
// Only absolute filesystem paths and abstract "@name" sockets are accepted.
// Other transports systemd can use (vsock) are ignored, not guessed at.
func New() *Notifier {
	addr := os.Getenv("NOTIFY_SOCKET")
	_ = os.Unsetenv("NOTIFY_SOCKET")

	if !strings.HasPrefix(addr, "/") && !strings.HasPrefix(addr, "@") {
		return &Notifier{}
	}

	return &Notifier{addr: addr}
}

// Enabled reports whether notifications will actually be sent.
func (n *Notifier) Enabled() bool {
	return n != nil && n.addr != ""
}

// Ready tells systemd the service has finished starting and is serving.
func (n *Notifier) Ready() error { return n.send("READY=1") }

// Stopping tells systemd the service has begun shutting down.
func (n *Notifier) Stopping() error { return n.send("STOPPING=1") }

// Status sets the free-form status line shown by `systemctl status`.
// Newlines are replaced: a newline starts a new assignment in the protocol,
// so unsanitised text could otherwise smuggle in "READY=1".
func (n *Notifier) Status(text string) error {
	text = strings.NewReplacer("\n", " ", "\r", " ", "\x00", " ").Replace(text)
	return n.send("STATUS=" + text)
}

func (n *Notifier) send(state string) error {
	if !n.Enabled() {
		return nil
	}

	name := n.addr
	if strings.HasPrefix(name, "@") {
		name = "\x00" + name[1:] // abstract namespace
	}

	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: name, Net: "unixgram"})
	if err != nil {
		return fmt.Errorf("connect to notify socket: %w", err)
	}
	defer conn.Close()

	if err := conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}

	if _, err := conn.Write([]byte(state)); err != nil {
		return fmt.Errorf("write notification: %w", err)
	}

	return nil
}

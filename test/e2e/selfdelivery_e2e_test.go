package e2e

import (
	"context"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// A node must never apply a message that carries its OWN sender label, whatever address it was delivered from.
// (The original ":9090 dials itself" bug made nodes deliver to themselves; discovery now ignores a node's own id,
// but that is one layer. This is the other: even if some path delivered a node's own message back to it, it would be
// refused and logged instead of being applied as if a peer had copied it.) The sender label is the node ID the daemon
// logs at startup.
func TestADaemonRefusesAMessageCarryingItsOwnSenderLabel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping daemon process test in short mode")
	}
	dir := t.TempDir()
	bin := buildDaemon(t, dir)
	tcp, udp := freeTCPPort(t), freeUDPPort(t)
	a := startLoopbackNode(t, bin, dir, "a", tcp, udp, freeUDPPort(t))

	m := regexp.MustCompile(`node ID: ([0-9a-f]{16})`).FindStringSubmatch(a.logs.String())
	if m == nil {
		t.Fatalf("no node ID in the log:\n%s", a.logs.String())
	}
	raw, _ := hex.DecodeString(m[1])
	var self clipcrypto.SenderID
	copy(self[:], raw)

	cipher, err := clipcrypto.NewCipher(daemonPassword)
	if err != nil {
		t.Fatal(err)
	}
	addr := "127.0.0.1:" + strconv.Itoa(tcp)
	send := func(label clipcrypto.SenderID, text string) {
		msg, err := wire.SealItem(cipher, label, clipboard.Item{Data: []byte(text), Format: clipboard.FormatText}, wire.CopyNow())
		if err != nil {
			t.Fatal(err)
		}
		if err := transport.Send(context.Background(), addr, msg); err != nil {
			t.Fatal(err)
		}
	}

	// Its own label: refused, logged, clipboard untouched. The log line is the positive event we wait for.
	send(self, "an item that claims to come from this very node")
	eventually(t, "the daemon to refuse its own message", 10*time.Second, func() bool {
		return strings.Contains(a.logs.String(), "own sender label")
	})
	if got := a.clip(); got != "" {
		t.Fatalf("the clipboard was written with a self-delivered item: %q", got)
	}

	// Control: another label is applied (so the refusal above was about the label, nothing else).
	send(clipcrypto.SenderID{9, 9, 9, 9, 9, 9, 9, 9}, "an item from a different node")
	eventually(t, "a message from another node to be applied", 10*time.Second, func() bool {
		return a.clip() == "an item from a different node"
	})
}

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// maxConcurrentFetchServes bounds how many fetch requests are answered at once. Each answer holds a
// sealed copy of the item in memory while it is written, so an unbounded number would let a peer that
// repeatedly asks multiply memory use.
const maxConcurrentFetchServes = 4

// selfDeliveryReason is logged when a message carries this node's own sender label.
const selfDeliveryReason = "message carries this node's own sender label (self-delivery)"

// pullService is the daemon's side of debounced pull: it decides whether an outgoing item is sent inline
// or announced, answers fetch requests for what it announced, and routes ref/data messages to the puller.
// It is NOT lazy transfer; see docs/DECISIONS.md.
type pullService struct {
	cph        *clipcrypto.Cipher
	self       clipcrypto.SenderID
	threshold  int64 // announce items of at least this many content bytes; 0 = never
	maxContent int64 // largest content accepted
	port       uint16
	snaps      *syncengine.Snapshots
	puller     *syncengine.Puller
	serving    chan struct{}
	// onReject is told of every refused message (logging in production; tests wait on it).
	onReject func(remote net.Addr, reason any)
	request  func(ctx context.Context, addr string, msg protocol.Message, maxBody uint32) (protocol.Message, error)
}

// seal is the sealFunc: inline for small items, a ref (plus a stored snapshot) for large ones.
func (s *pullService) seal(item clipboard.Item, meta syncengine.Meta) (protocol.Message, error) {
	cm := wire.CopyMeta{CopiedAt: meta.CopiedAt, Seq: meta.Seq}

	if s.threshold <= 0 || int64(len(item.Data)) < s.threshold {
		return wire.SealItem(s.cph, s.self, item, cm)
	}

	if err := clipboard.Validate(item); err != nil {
		return protocol.Message{}, err
	}

	ref, err := wire.NewRef(item, cm, s.snaps.Put(item), s.port)
	if err != nil {
		return protocol.Message{}, err
	}

	return wire.SealRef(s.cph, s.self, ref)
}

// handle processes a ref, fetch or data message. It returns false for other types (clips).
func (s *pullService) handle(ctx context.Context, remote net.Addr, msg protocol.Message, reply transport.Replier) bool {
	reject := func(reason any) {
		if s.onReject != nil {
			s.onReject(remote, reason)
			return
		}
		slog.Warn("rejected incoming clipboard message", "remote", remote.String(), "reason", reason)
	}

	switch msg.Header.Type {
	case protocol.TypeRef:
		ref, from, err := wire.OpenRef(s.cph, msg)
		if err != nil {
			reject(err)
			if a, ok := rejectionAck(err); ok {
				sendAck(s.cph, s.self, reply, a)
			}
			return true
		}
		nack := func(code wire.AckCode, why string) {
			sendAck(s.cph, s.self, reply, wire.Ack{Status: wire.AckRejected, Code: code, Detail: why})
		}
		if from == s.self {
			reject(selfDeliveryReason)
			nack(wire.CodeSelf, selfDeliveryReason)
			return true
		}
		if ref.Size > uint64(s.maxContent) {
			why := fmt.Sprintf("announced item of %d bytes exceeds max-payload-size %d", ref.Size, s.maxContent)
			reject(why)
			nack(wire.CodeTooLarge, why)
			return true
		}
		if err := checkAnnounced(ref); err != nil {
			reject(err)
			nack(wire.CodeUnsupported, err.Error())
			return true
		}
		host, _, err := net.SplitHostPort(remote.String())
		if err != nil {
			reject(err)
			return true
		}
		s.puller.OnAnnounce(ctx, syncengine.Announcement{
			Ref:  ref,
			From: from,
			Addr: net.JoinHostPort(host, strconv.Itoa(int(ref.Port))),
		})
		sendAck(s.cph, s.self, reply, wire.Ack{Status: wire.AckApplied})

	case protocol.TypeFetch:
		token, from, err := wire.OpenFetch(s.cph, msg)
		if err != nil {
			reject(err)
			return true
		}
		if from == s.self {
			reject(selfDeliveryReason)
			return true
		}
		select {
		case s.serving <- struct{}{}:
			defer func() { <-s.serving }()
		default:
			slog.Warn("refused a fetch request: too many are being answered", "remote", remote.String(), "limit", maxConcurrentFetchServes)
			return true
		}
		s.serveFetch(remote, token, reply)

	case protocol.TypeData:
		// Data is only ever the reply to our own fetch, on the connection we opened.
		reject("unsolicited data message")

	default:
		return false
	}

	return true
}

// checkAnnounced applies the cheap checks on a ref that do not need the data: the content must be of a
// supported format and an image must not announce an absurd size before a byte is fetched.
func checkAnnounced(ref wire.Ref) error {
	if !ref.Format.Supported() {
		return fmt.Errorf("%w: %q", wire.ErrUnsupportedFormat, string(ref.Format))
	}
	return nil
}

func (s *pullService) serveFetch(remote net.Addr, token wire.Token, reply transport.Replier) {
	var (
		msg protocol.Message
		err error
	)

	if item, ok := s.snaps.Get(token); ok {
		msg, err = wire.SealData(s.cph, s.self, token, item)
	} else {
		slog.Info("a peer asked for an item that was replaced or has expired", "remote", remote.String())
		msg, err = wire.SealGone(s.cph, s.self, token)
	}
	if err != nil {
		slog.Error("failed to seal a fetch reply", "err", err)
		return
	}

	if err := reply(msg); err != nil {
		slog.Warn("failed to send a fetch reply", "remote", remote.String(), "err", err)
		return
	}

	slog.Debug("served a fetch", "remote", remote.String(), "bytes", len(msg.Body))
}

// fetch is the puller's Fetch: it asks the announcing peer for the bytes and verifies them against the
// ref. A reply that does not match is an error, never an item.
func (s *pullService) fetch(ctx context.Context, a syncengine.Announcement) (clipboard.Item, error) {
	req, err := wire.SealFetch(s.cph, s.self, a.Ref.Token)
	if err != nil {
		return clipboard.Item{}, err
	}

	reply, err := s.request(ctx, a.Addr, req, uint32(s.maxContent+int64(clipcrypto.SealOverhead)+64))
	if err != nil {
		return clipboard.Item{}, err
	}

	// wire.ErrGone is syncengine.ErrGone: the puller treats it as "superseded", not a failure.
	return wire.OpenData(s.cph, reply, a.Ref)
}

// logPullEvent reports every puller outcome. Metadata only, never clipboard content.
func logPullEvent(e syncengine.PullEvent) {
	attrs := []any{"peer", e.Ann.Addr, "format", string(e.Ann.Ref.Format), "bytes", e.Ann.Ref.Size}

	switch e.Kind {
	case syncengine.PullFailed:
		slog.Warn("could not fetch an announced clipboard item", append(attrs, "err", e.Err)...)
	case syncengine.PullGone, syncengine.PullSuperseded, syncengine.PullSkippedOlder, syncengine.PullReplaced:
		slog.Info("skipped an announced clipboard item", append(attrs, "why", e.Kind.String())...)
	default:
		slog.Debug("debounced pull", append(attrs, "event", e.Kind.String())...)
	}
}

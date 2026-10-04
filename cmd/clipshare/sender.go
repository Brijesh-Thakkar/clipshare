package main

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
)

// sealFunc turns a clipboard item into a protocol message whose header is bound into
// the sealed body (wire.SealItem in production).
type sealFunc func(item clipboard.Item, meta syncengine.Meta) (protocol.Message, error)

// messageSender delivers one already-sealed message to one peer address
// (transport.Send in production).
type messageSender func(ctx context.Context, addr string, msg protocol.Message) error

// newSender returns the SendFunc used by the dispatcher: it seals the item ONCE per
// call (fresh timestamp and nonce at send time, which matters for held items) and
// delivers the same authenticated message to every peer concurrently. It returns
// how many peers accepted it. Logs carry sizes and addresses only, never clipboard
// content.
func newSender(seal sealFunc, deliver messageSender) syncengine.SendFunc {
	return func(ctx context.Context, peers []string, item clipboard.Item, meta syncengine.Meta) int {
		if len(peers) == 0 {
			return 0
		}

		msg, err := seal(item, meta)
		if err != nil {
			slog.Error("failed to seal clipboard item", "err", err)
			return 0
		}

		slog.Debug("sending encrypted clipboard item", "bytes", len(msg.Body), "peers", len(peers))

		var (
			wg        sync.WaitGroup
			delivered atomic.Int32
		)

		for _, addr := range peers {
			addr := addr

			wg.Add(1)

			go func() {
				defer wg.Done()

				start := time.Now()

				if err := deliver(ctx, addr, msg); err != nil {
					if pr, ok := asRejection(err); ok {
						// The peer got the copy and REFUSED it. From this side the send used to look successful.
						slog.Warn("a peer rejected our copy", "peer", addr, "reason", pr.ack.Detail,
							"kind", ackCodeName(pr.ack.Code), "hint", hintFor(pr.ack.Code))
						return
					}
					// A peer may be temporarily unavailable; keep going.
					if ctx.Err() == nil {
						slog.Warn("failed to send clipboard", "peer", addr, "err", err)
					}
					return
				}

				delivered.Add(1)
				slog.Debug("sent encrypted clipboard item", "bytes", len(msg.Body), "peer", addr, "took", time.Since(start))
			}()
		}

		wg.Wait()

		return int(delivered.Load())
	}
}

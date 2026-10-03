package main

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	syncengine "github.com/Brijesh-Thakkar/clipshare/pkg/sync"
)

// encryptor is the part of *crypto.Cipher the sender needs.
type encryptor interface {
	Encrypt(plaintext []byte, sender clipcrypto.SenderID, format string) ([]byte, error)
}

// frameSender delivers one already-encrypted item to one peer address
// (transport.Send in production).
type frameSender func(ctx context.Context, addr string, item clipboard.Item) error

// newSender returns the SendFunc used by the dispatcher: it encrypts the item
// ONCE per call (fresh timestamp and nonce at send time, which matters for held
// items) and delivers the same authenticated ciphertext to every peer
// concurrently. It returns how many peers accepted it. Logs carry sizes and
// addresses only, never clipboard content.
func newSender(enc encryptor, id clipcrypto.SenderID, deliver frameSender) syncengine.SendFunc {
	return func(ctx context.Context, peers []string, item clipboard.Item) int {
		if len(peers) == 0 {
			return 0
		}

		ciphertext, err := enc.Encrypt(item.Data, id, string(item.Format))
		if err != nil {
			slog.Error("failed to encrypt clipboard item", "err", err)
			return 0
		}

		item.Data = ciphertext

		slog.Debug("sending encrypted clipboard item", "bytes", len(item.Data), "peers", len(peers))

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

				if err := deliver(ctx, addr, item); err != nil {
					// A peer may be temporarily unavailable; keep going.
					if ctx.Err() == nil {
						slog.Warn("failed to send clipboard", "peer", addr, "err", err)
					}
					return
				}

				delivered.Add(1)
				slog.Debug("sent encrypted clipboard item", "bytes", len(item.Data), "peer", addr, "took", time.Since(start))
			}()
		}

		wg.Wait()

		return int(delivered.Load())
	}
}

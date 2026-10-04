package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// ackWait is how long a sender waits for the receiver's ack. A receiver that predates acks closes the connection at once,
// which is recognised immediately, so this only bounds a slow or hung one.
const ackWait = 3 * time.Second

// maxAckBody bounds the ack a sender will read: status, code and at most wire.MaxAckDetail bytes, plus the seal overhead.
const maxAckBody = clipcrypto.SealOverhead + 2 + wire.MaxAckDetail + 64

// peerRejection is a delivery the peer received but REFUSED, with the reason it gave. Before acks the sender saw "sent" and
// the user never learned why the copy did not appear on the other machine.
type peerRejection struct{ ack wire.Ack }

func (e *peerRejection) Error() string {
	return fmt.Sprintf("the peer rejected the copy (%s): %s", ackCodeName(e.ack.Code), e.ack.Detail)
}

func ackCodeName(c wire.AckCode) string {
	switch c {
	case wire.CodeClockSkew:
		return "clock mismatch"
	case wire.CodeReplay:
		return "replay"
	case wire.CodeTooLarge:
		return "too large"
	case wire.CodeUnsupported:
		return "unsupported"
	case wire.CodeInvalid:
		return "invalid content"
	case wire.CodeSelf:
		return "own message"
	}
	return "other"
}

// hintFor says what to do about a rejection.
func hintFor(c wire.AckCode) string {
	switch c {
	case wire.CodeClockSkew:
		return "the clocks of the two machines differ by more than 60 s: enable NTP on both"
	case wire.CodeTooLarge:
		return "the peer's max-payload-size is smaller than this item: give every machine the same -max-payload-size"
	case wire.CodeUnsupported:
		return "the peer cannot handle this format or message type: are all machines running the same version?"
	case wire.CodeReplay:
		return "the peer saw this exact message before; this should not happen in normal use"
	}
	return "see the peer's log for details"
}

// newDeliver is the production messageSender: it sends the message and reads the receiver's ack. No ack (an older
// receiver, a slow one) is a normal, unacknowledged delivery; a rejection is returned as a *peerRejection.
func newDeliver(cph *clipcrypto.Cipher) messageSender {
	return func(ctx context.Context, addr string, msg protocol.Message) error {
		reply, err := transport.SendExpectingReply(ctx, addr, msg, uint32(maxAckBody), ackWait)
		if err != nil {
			return err
		}
		if reply == nil {
			return nil
		}

		a, _, err := wire.OpenAck(cph, *reply)
		if err != nil {
			slog.Debug("ignored an unusable ack", "peer", addr, "err", err)
			return nil
		}

		switch a.Status {
		case wire.AckRejected:
			return &peerRejection{ack: a}
		case wire.AckSuperseded:
			slog.Info("the peer kept a newer copy of its own and ignored this one", "peer", addr)
		}

		return nil
	}
}

// asRejection extracts a *peerRejection from a delivery error.
func asRejection(err error) (*peerRejection, bool) {
	var pr *peerRejection
	if errors.As(err, &pr) {
		return pr, true
	}
	return nil, false
}

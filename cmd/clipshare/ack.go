package main

import (
	"errors"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
	"github.com/Brijesh-Thakkar/clipshare/pkg/transport"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// rejectionAck turns a refusal into the ack to send back, if the refusal happened AFTER authentication. A message that
// failed authentication (wrong password, corrupt) gets no ack: the sender is not provably a password holder, and an ack
// would be a free oracle. Everything below needed the key to get this far, so the reply can be trusted by the sender.
func rejectionAck(err error) (wire.Ack, bool) {
	var code wire.AckCode

	switch {
	case errors.Is(err, clipcrypto.ErrStaleMessage), errors.Is(err, wire.ErrCopyTimeInFuture):
		code = wire.CodeClockSkew
	case errors.Is(err, clipcrypto.ErrReplay), errors.Is(err, clipcrypto.ErrReplayCacheFull):
		code = wire.CodeReplay
	case errors.Is(err, clipboard.ErrTooLarge), errors.Is(err, protocol.ErrPayloadTooLarge):
		code = wire.CodeTooLarge
	case errors.Is(err, clipboard.ErrInvalid), errors.Is(err, wire.ErrBadCopyMeta), errors.Is(err, wire.ErrBadRef):
		code = wire.CodeInvalid
	case errors.Is(err, wire.ErrUnsupportedFormat):
		code = wire.CodeUnsupported
	default:
		return wire.Ack{}, false // includes ErrInvalidPassword: unauthenticated, no reply
	}

	return wire.Ack{Status: wire.AckRejected, Code: code, Detail: err.Error()}, true
}

// sendAck seals and writes an ack on the connection the message arrived on. Failure to reply is not an error worth
// reporting: the sender may already have gone (an older sender does not wait for one).
func sendAck(cph *clipcrypto.Cipher, self clipcrypto.SenderID, reply transport.Replier, a wire.Ack) {
	if reply == nil {
		return
	}
	if m, err := wire.SealAck(cph, self, a); err == nil {
		_ = reply(m)
	}
}

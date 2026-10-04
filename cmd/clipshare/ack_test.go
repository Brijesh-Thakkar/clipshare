package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	clipcrypto "github.com/Brijesh-Thakkar/clipshare/pkg/crypto"
	"github.com/Brijesh-Thakkar/clipshare/pkg/wire"
)

// A refusal is acknowledged only if it happened AFTER authentication. A message that failed authentication gets no
// reply at all: an ack to an unauthenticated sender would be a free oracle for guessing the password.
func TestOnlyAuthenticatedRefusalsAreAcknowledged(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		code wire.AckCode
		ok   bool
	}{
		"stale timestamp":    {clipcrypto.ErrStaleMessage, wire.CodeClockSkew, true},
		"future copy time":   {fmt.Errorf("%w: 2h ahead", wire.ErrCopyTimeInFuture), wire.CodeClockSkew, true},
		"replay":             {clipcrypto.ErrReplay, wire.CodeReplay, true},
		"too large":          {fmt.Errorf("%w: more than 5", clipboard.ErrTooLarge), wire.CodeTooLarge, true},
		"invalid image":      {clipboard.ErrInvalid, wire.CodeInvalid, true},
		"bad metadata":       {wire.ErrBadCopyMeta, wire.CodeInvalid, true},
		"unsupported format": {wire.ErrUnsupportedFormat, wire.CodeUnsupported, true},
		"wrong password":     {clipcrypto.ErrInvalidPassword, 0, false},
		"too short":          {clipcrypto.ErrCiphertextTooShort, 0, false},
		"unknown error":      {errors.New("something else"), 0, false},
	} {
		a, ok := rejectionAck(tc.err)
		if ok != tc.ok || (ok && (a.Code != tc.code || a.Status != wire.AckRejected || a.Detail == "")) {
			t.Errorf("%s: got %+v ok=%v, want code %d ok=%v", name, a, ok, tc.code, tc.ok)
		}
	}
}

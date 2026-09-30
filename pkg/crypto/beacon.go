package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
)

// BeaconAuth signs and verifies discovery beacons with HMAC-SHA256 under a
// key that is HKDF-separated from the message-encryption key. Only holders
// of the password can produce a beacon that verifies, which turns discovery
// from "anyone on the LAN may announce a peer" into "only password holders
// may". It does not identify WHICH holder.
type BeaconAuth struct {
	key []byte
}

// BeaconAuth returns the beacon signer/verifier for this Cipher's password.
func (c *Cipher) BeaconAuth() *BeaconAuth {
	return &BeaconAuth{key: c.beaconKey}
}

// Sign returns HMAC-SHA256(key, msg).
func (b *BeaconAuth) Sign(msg []byte) []byte {
	m := hmac.New(sha256.New, b.key)
	m.Write(msg)
	return m.Sum(nil)
}

// Verify reports, in constant time, whether mac authenticates msg.
func (b *BeaconAuth) Verify(msg, mac []byte) bool {
	return hmac.Equal(b.Sign(msg), mac)
}

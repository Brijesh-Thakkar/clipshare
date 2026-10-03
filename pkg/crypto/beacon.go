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

// LegacyBeaconAuth returns a verifier for the PREVIOUS protocol version's beacons. It
// exists only so a pre-v3 peer's beacon can be authenticated and reported as "an older
// peer needs upgrading"; a beacon that verifies this way is never registered and the key
// is never used for anything else. (It can also sign, which tests use to play an old peer.)
func (c *Cipher) LegacyBeaconAuth() *BeaconAuth {
	return &BeaconAuth{key: c.legacyBeaconKey}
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

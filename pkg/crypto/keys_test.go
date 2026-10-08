package crypto

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"testing"
	"time"
)

var fixedMaster = bytes.Repeat([]byte{0x42}, kdfKeyLen)

func TestEveryKeyIsIndependent(t *testing.T) {
	k, err := deriveKeys(fixedMaster)
	if err != nil {
		t.Fatal(err)
	}

	named := map[string][]byte{
		"message v3":       k.message,
		"beacon v3":        k.beacon,
		"legacy beacon v2": k.legacyBeacon,
	}
	for a, ka := range named {
		if len(ka) != kdfKeyLen || bytes.Equal(ka, make([]byte, kdfKeyLen)) {
			t.Fatalf("%s is empty or the wrong length", a)
		}
		for b, kb := range named {
			if a != b && bytes.Equal(ka, kb) {
				t.Fatalf("%s and %s are the same key", a, b)
			}
		}
		if bytes.Equal(ka, fixedMaster) {
			t.Fatalf("%s equals the master key", a)
		}
	}
}

// Labels carry the protocol version, so a bump changes every key.
func TestLabelsAreVersionBound(t *testing.T) {
	if keyInfo(purposeMessage, 3) == keyInfo(purposeMessage, 2) {
		t.Fatal("labels do not depend on the version")
	}
	if got, want := keyInfo(purposeMessage, KeyVersion), "clipshare v3 message key"; got != want {
		t.Fatalf("label = %q, want %q", got, want)
	}
	// The legacy beacon label is exactly what the v2 build used, byte for byte: that is what
	// lets a v2 peer's beacon be recognised.
	if got, want := keyInfo(purposeBeacon, legacyKeyVersion), "clipshare v2 beacon auth key"; got != want {
		t.Fatalf("legacy label = %q, want %q", got, want)
	}
}

// ---- cross-version tests -------------------------------------------------------------------

// v2Seal reproduces, byte for byte, how a version-2 build sealed a message:
//
//	[0x02][sender 8][timestamp 8][nonce 12][ciphertext||tag],  AAD = 0x02||sender||ts||len(format)||format
//
// with a caller-chosen key, so tests can show what a v2 message does when it meets a v3 receiver.
func v2Seal(t *testing.T, key []byte, plaintext []byte, sender SenderID, ts uint64, format string) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}

	aad := []byte{0x02}
	aad = append(aad, sender[:]...)
	aad = binary.BigEndian.AppendUint64(aad, ts)
	aad = binary.BigEndian.AppendUint16(aad, uint16(len(format)))
	aad = append(aad, format...)

	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}

	out := []byte{0x02}
	out = append(out, sender[:]...)
	out = binary.BigEndian.AppendUint64(out, ts)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plaintext, aad)
}

// A v3 cipher built from the same password as a v2 peer must not open that peer's messages,
// however they are presented.
func TestV2MessagesCannotBeOpenedByV3(t *testing.T) {
	const password = "same-password-on-both-versions"
	c := newTestCipher(t, password)

	// The v2 build's message key: same master, the v2 label.
	master := masterFor(password)
	v2Key, err := hkdfFor(master, keyInfo(purposeMessage, 2))
	if err != nil {
		t.Fatal(err)
	}

	sender := SenderID{1, 2, 3, 4, 5, 6, 7, 8}
	now := uint64(time.Now().UnixMilli())
	env := v2Seal(t, v2Key, []byte("a real v2 clipboard item"), sender, now, "text/plain;charset=utf-8")

	header := testHeader()
	for name, body := range map[string][]byte{
		"whole v2 envelope as the body":        env,
		"v2 envelope without its version byte": env[1:],
	} {
		if _, _, err := c.Open(body, header); !errors.Is(err, ErrInvalidPassword) && !errors.Is(err, ErrCiphertextTooShort) {
			t.Errorf("%s: a v2 message was accepted by a v3 receiver (err = %v)", name, err)
		}
	}
}

// WHY the labels are version-bound. With a SHARED key, a v2 message and a v3 message are
// told apart only by their associated data, and the two layouts can be made to coincide:
//
//	v2 AAD = 0x02 || sender(8) || ts(8) || len(format)(2) || format
//	v3 AAD = header(16) || sender'(8) || ts'(8)
//
// For a 13-byte format string both are 32 bytes, and a crafted v2 message can be re-split
// into a v3 header, sender and timestamp so that the SAME AAD bytes are authenticated. The
// framing layer would still reject that header (it does not start with the magic), but that
// is a different layer doing the work; at the crypto layer, shared keys accept it.
//
// This test builds that message and shows: under a shared key the AEAD accepts it (so the
// old design relied on the framing layer), and under version-bound keys it is rejected.
func TestSharedKeysWouldAcceptACraftedCrossVersionMessage(t *testing.T) {
	const password = "same-password-on-both-versions"
	master := masterFor(password)

	v3Key, _ := hkdfFor(master, keyInfo(purposeMessage, KeyVersion))
	v2Key, _ := hkdfFor(master, keyInfo(purposeMessage, 2))

	now := uint64(time.Now().UnixMilli())
	var nowBytes [8]byte
	binary.BigEndian.PutUint64(nowBytes[:], now)

	// A 13-byte "format" whose bytes 5..12 are a current ms timestamp (what a v3 receiver will
	// parse as ts'), so the crafted message also passes the replay window.
	format := string(append([]byte("XXXXX"), nowBytes[:]...))
	if len(format) != 13 {
		t.Fatal("test setup: format is not 13 bytes")
	}

	sender := SenderID{9, 9, 9, 9, 9, 9, 9, 9}
	ts0 := uint64(0x0102030405060708)
	plaintext := []byte("crafted across versions")

	craft := func(key []byte) (header, body []byte) {
		env := v2Seal(t, key, plaintext, sender, ts0, format)
		// env = 0x02 || sender(8) || ts0(8) || nonce(12) || ct||tag
		v2AAD := []byte{0x02}
		v2AAD = append(v2AAD, sender[:]...)
		v2AAD = binary.BigEndian.AppendUint64(v2AAD, ts0)
		v2AAD = binary.BigEndian.AppendUint16(v2AAD, uint16(len(format)))
		v2AAD = append(v2AAD, format...)
		if len(v2AAD) != 32 {
			t.Fatalf("v2 AAD is %d bytes, want 32", len(v2AAD))
		}

		// Re-split the same 32 AAD bytes as header(16) || sender'(8) || ts'(8).
		header = append([]byte(nil), v2AAD[:16]...)
		body = append(body, v2AAD[16:24]...) // sender'
		body = append(body, v2AAD[24:32]...) // ts'  (== the timestamp bytes inside `format`)
		body = append(body, env[17:]...)     // nonce || ciphertext || tag, untouched
		return header, body
	}

	// 1. The weakness, demonstrated: a receiver whose key is the SAME as the v2 key accepts it.
	sharedKeyReceiver := &Cipher{now: time.Now, replay: newReplayGuard(DefaultMaxSkew, 16)}
	block, _ := aes.NewCipher(v2Key)
	sharedKeyReceiver.aead, _ = cipher.NewGCM(block)
	h, b := craft(v2Key)
	got, _, err := sharedKeyReceiver.Open(b, h)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("expected the shared-key receiver to ACCEPT the crafted cross-version message (this demonstrates the weakness), got err=%v", err)
	}

	// 2. The real v3 receiver, whose key is version-bound, rejects the very same construction.
	real := newTestCipher(t, password)
	if string(v3Key) == string(v2Key) {
		t.Fatal("v2 and v3 message keys are equal")
	}
	h, b = craft(v2Key)
	if _, _, err := real.Open(b, h); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("v3 receiver accepted a cross-version message: %v", err)
	}
}

// The other direction: a v3 message presented to a v2 receiver (which has the v2 key).
func TestV3MessagesCannotBeOpenedWithTheV2Key(t *testing.T) {
	const password = "same-password-on-both-versions"
	c := newTestCipher(t, password)
	body, err := c.Seal([]byte("a v3 clipboard item"), testSender, testHeader())
	if err != nil {
		t.Fatal(err)
	}

	v2Key, _ := hkdfFor(masterFor(password), keyInfo(purposeMessage, 2))
	block, _ := aes.NewCipher(v2Key)
	gcm, _ := cipher.NewGCM(block)

	// A v2 receiver parsing the v3 body as [sender][ts][nonce][ct]: whatever AAD it builds,
	// the key is wrong, so authentication fails.
	nonce := body[16:28]
	for _, aad := range [][]byte{testHeader(), nil, body[:16], append(testHeader(), body[:16]...)} {
		if _, err := gcm.Open(nil, nonce, body[28:], aad); err == nil {
			t.Fatal("a v3 message authenticated under the v2 key")
		}
	}
}

func TestLegacyBeaconAuthIsADifferentKeyFromTheCurrentOne(t *testing.T) {
	c := newTestCipher(t, "pw")
	msg := []byte("beacon-bytes")

	if bytes.Equal(c.BeaconAuth().Sign(msg), c.LegacyBeaconAuth().Sign(msg)) {
		t.Fatal("current and legacy beacon keys are the same")
	}
	if c.BeaconAuth().Verify(msg, c.LegacyBeaconAuth().Sign(msg)) {
		t.Fatal("a legacy-key MAC verified as a current-version beacon")
	}
	if c.LegacyBeaconAuth().Verify(msg, c.BeaconAuth().Sign(msg)) {
		t.Fatal("a current-version MAC verified as a legacy beacon")
	}

	// Two peers with the same password agree on both keys.
	d := newTestCipher(t, "pw")
	if !d.LegacyBeaconAuth().Verify(msg, c.LegacyBeaconAuth().Sign(msg)) {
		t.Fatal("peers with the same password disagree on the legacy beacon key")
	}
}

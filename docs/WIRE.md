# ClipShare Wire Protocol, version 3

Status: implemented on branch `feat/m3-wire-format` (text clips only so far). This document is the
specification for review; the code in `pkg/protocol` (header, framing), `pkg/crypto` (sealed body) and
`pkg/wire` (joining them) must match it, and `TestWireSpecExampleVector` fails if the example below drifts.
Reasoning for each decision is in `docs/DECISIONS.md` ("M3 step 1").

**Version 3 is a breaking change.** Versions 1 and 2 (the pre-M3 `[u32 length][u8 format][data]` frame, with
the version-2 envelope) are not compatible, and every peer must be upgraded together. Mixed networks fail
loudly, not silently: see section 8.

## 1. Layers

```
TCP connection (one message per connection today)
 └─ message  = header (16 bytes, plaintext)  ||  body (header.Length bytes)
      └─ body for TypeClip = sealed body = sender || timestamp || nonce || AES-256-GCM(ciphertext || tag)
           └─ plaintext = the clipboard bytes (format given by header.Format)
```

Discovery is separate: signed JSON beacons over UDP broadcast (section 9).

## 2. The header (16 bytes, big endian)

| offset | size | field | rule |
|---|---|---|---|
| 0 | 4 | magic | `43 4C 53 48` ("CLSH") |
| 4 | 1 | version | `3` |
| 5 | 1 | type | a defined `MessageType` |
| 6 | 2 | flags | only bits this build implements (none yet) |
| 8 | 2 | format | a defined `FormatID`; `0` only for types that carry no format |
| 10 | 2 | reserved | must be `0` |
| 12 | 4 | length | body bytes that follow; checked against the receiver's limit **before** any body byte is read |

**Invariant for every future version:** the magic is at offsets 0-3 and the version at offset 4, forever.
That lets any build, old or new, recognise a ClipShare message and say "unsupported version N" instead of
misparsing. The version is checked immediately after the magic, before any other field is interpreted.

Example (a text clip whose sealed body is 60 bytes: 44 bytes of overhead + a 16-byte clipboard item):

```
43 4c 53 48 | 03 | 01 | 00 00 | 00 01 | 00 00 | 00 00 00 3c
   "CLSH"   | v3 | clip| flags | text  | rsvd  | length = 60
```

### Message types

| id | name | status |
|---|---|---|
| 0 | invalid | never valid |
| 1 | `clip` | **implemented**: a whole clipboard item, inline |
| 2 | `ref` | defined, **not implemented**: announces a lazily transferred item (size, content hash, transfer token) |
| 3 | `fetch` | defined, **not implemented**: asks for the bytes behind a token |
| 4 | `data` | defined, **not implemented**: carries (a chunk of) the requested bytes |
| 0x05-0x0F | | reserved for further clipboard-transfer messages |
| 0x10-0x1F | | reserved for pairing / key agreement (a future Noise handshake) |
| 0x20-0x7F | | unassigned |
| 0x80-0xFF | | reserved for experiments, never assigned |

A defined-but-unimplemented type is *framed* correctly and then refused by the daemon with a logged reason
(it is not silently ignored).

### Format ids

A small numeric registry, not a MIME string: a fixed-width field cannot overflow, cannot contain control
characters, and its meaning is fixed by this table.

| id | MIME | status |
|---|---|---|
| 0 | (none) | for messages that concern no format |
| 1 | `text/plain;charset=utf-8` | implemented |
| 2 | `image/png` | defined; the framing accepts it, the X11 backend is step 4 of M3 |
| 3 | `text/html` | reserved, **unsupported**: refused with `ErrUnsupportedFormat` so the id is never reused |
| 4-0x7FFF | | unassigned |
| 0x8000-0xFFFF | | experiments, never assigned |

### Flags (fail closed)

A receiver **must refuse** any message with a flag set that it does not implement. It never ignores bits it
does not understand: an ignored "compressed" or "different key" bit would make it misread the body.

| bits | meaning | v3 |
|---|---|---|
| 0 | compressed body | reserved for M4; refused |
| 1-3 | compression algorithm | reserved for M4; refused |
| 4-7 | stream/chunk semantics for lazy transfer | reserved; refused |
| 8-11 | key mode: `0` = shared-password key | non-zero reserved for session keys from a future Noise pairing; refused |
| 12-15 | | reserved; refused |

## 3. The sealed body (`clip`)

```
[ sender (8) ][ timestamp: unix milliseconds (8) ][ nonce (12, random) ][ ciphertext ][ tag (16) ]
```

`crypto.SealOverhead` = 44 bytes. The body length in the header is therefore `44 + len(plaintext)`.

**Associated data = the 16 header bytes verbatim || sender || timestamp.** So *every bit* of the header (version,
type, flags, format, length) is authenticated even though it is sent in clear. `TestEveryHeaderBitIsAuthenticated`
flips each of the 128 header bits and requires decryption to fail. Consequences: a captured text clip cannot be
relabelled as an image, a clip body cannot be replayed as a fetch or data message, and a changed length cannot make
the stream parse differently, all without invalidating the tag.

Key: Argon2id(password, fixed application salt) once at startup, then HKDF-SHA256 to purpose-bound AND
**version-bound** keys: the HKDF info string is `"clipshare v<protocol version> <purpose>"`, so v3 message and beacon keys
are independent of any other version's, even from the same password. (v3 also derives the v2-labelled *beacon* key,
solely to authenticate "an older peer is on this network" reports; no older message key is ever derived.) Nonces are
random 96-bit values (analysis in `DECISIONS.md`, M1.4).

**Replay protection (receiver, after authentication):** the timestamp must be within +/-60 s of the receiver's clock and
the (nonce, sender) pair must not have been seen in the window; a bounded cache fails closed when full.
`sender` is a *label* any password holder can claim, not an identity proof.

## 4. Limits

- Body length is checked against the receiver's limit before reading; the buffer then grows only as bytes arrive.
- Hard ceiling: `protocol.MaxPayloadSize` = 10 MiB per message body. Larger items are the job of lazy transfer (chunked).
- The configured `max_payload_size` is the largest clipboard *content*; the receiver's body limit is that plus
  `WireHeadroom` (4096), which covers the 44-byte overhead with room for growth.
- Connection admission limits (32 total, 4 per source IP, rate limit) apply before any parsing.

## 5. Reserved space

Header: the 2 reserved bytes (must be zero) and the flag bits above. Message types and format ids: the ranges
listed. Pairing (Noise_XX) and NFC tap-to-pair are future work and are **not** started; the key-mode nibble and the
`0x10-0x1F` type range exist so they can be added without another header change.

## 6. Parsing order and errors

Each rejection has its own error and, in the daemon, an observable event (see section 7).

| check, in order | error | meaning |
|---|---|---|
| fewer than 16 bytes | `ErrTruncated` | peer closed early |
| magic mismatch, and not a v2 frame | `ErrBadMagic` | not ClipShare |
| magic mismatch, looks like `[u32 len][0x01]` | `ErrLegacyFrame` | pre-v3 peer: "upgrade" |
| version != 3 | `ErrUnsupportedVersion` (`VersionError`) | different version, with NEWER/OLDER |
| reserved bytes != 0 | `ErrReservedNonZero` | |
| unsupported flag bits | `ErrUnsupportedFlags` (`FlagsError`) | |
| undefined type | `ErrUnknownType` | |
| undefined format id | `ErrUnknownFormat` | |
| defined but unimplemented format | `ErrUnsupportedFormat` | |
| `clip` with format 0 | `ErrFormatRequired` | |
| length > receiver limit | `ErrPayloadTooLarge` | refused before reading the body |
| body shorter than length | `ErrTruncated` | |
| authentication / replay (crypto, after framing) | `ErrInvalidPassword`, `ErrReplay`, `ErrStaleMessage`, ... | |

## 7. Observability (every rejection can be seen)

- Framing errors: `transport.Limits.OnFrameError` fires once per admitted connection that yields no valid message,
  with the specific error above. The daemon logs it at debug ("dropped invalid frame"). Tests wait on it.
- A pre-v3 or other-version peer is the one framing error a human can act on: it is logged at **warn**, throttled to
  one line per 30 s, with what to do ("upgrade so all peers match"), and is visible at the default log level.
- Crypto/format rejections: "rejected incoming clipboard message" with the reason (warn).
- A defined but unimplemented message type: rejected with its type named (warn), not ignored.

## 8. Compatibility policy

Exactly one protocol version is accepted: the one the build speaks. There is no negotiation. A peer on another
version is told so (sections 6, 7 and 9) and the user must upgrade all peers. Reason: the shared-password model has
no handshake in which to negotiate, and silent downgrade is a classic attack surface; the loud failure is the feature.

## 9. Discovery beacons

JSON over UDP broadcast, every 3 s: `{"id","addr","proto","ts","mac"}`. `proto` is the protocol version; `mac` is
HMAC-SHA256 (HKDF-separated key) over a length-prefixed encoding of `id, addr, ts, proto`, with a +/-60 s freshness
window. The host a peer is reached at is the packet's source IP; only the port comes from `addr`. An **authenticated**
beacon from a peer on another version (including a pre-v3 peer, recognised by verifying its old signing format) is not
registered, and is reported to the operator ("peer speaks an OLDER protocol ... upgrade").

## 10. Not yet specified

Lazy transfer (`ref`/`fetch`/`data` bodies, tokens, chunking, cancellation), copy metadata for conflict resolution,
compression (M4). They will extend this document and use only the reserved space above, so version 3 stays 3.

# ClipShare Threat Model

Status: describes the code on branch `hardening/m1-security` (envelope v2).
Everything here is **loopback-tested only**; two-machine behaviour on a real
network is unverified (GATE A deferred, see `docs/DECISIONS.md`).

## 1. What ClipShare is (and the trust model)

A daemon that copies your clipboard text to other machines on the same LAN.
Every device is configured with the **same shared password**. There is no
per-device identity, pairing, or central authority.

**Trust model: anyone who has the password is fully trusted.** They can read
every clipboard message and send messages that every peer will apply. This is
a *shared-secret* model, not "zero trust".

## 2. Assets

| Asset | Why it matters |
|---|---|
| Clipboard contents | Frequently contain passwords, tokens, personal data |
| Integrity of the clipboard | A forged/replayed paste can make a user paste an attacker's text (e.g. a command, a payment address) |
| The shared password | Compromise = total loss of confidentiality and integrity |
| Availability of the daemon | Should not be crashable or wedgeable by a LAN neighbour |
| The user's machine | The daemon parses network input; it must not be an entry point |

## 3. Attackers considered

| ID | Attacker | Capabilities |
|---|---|---|
| A1 | Passive LAN eavesdropper | Sees all UDP broadcasts and TCP traffic |
| A2 | Active LAN attacker without the password | Can send arbitrary UDP/TCP to our ports, spoof beacons, replay/modify/drop captured traffic, open many connections |
| A3 | Attacker who learns the password later | Holds recordings from the past |
| A4 | Malicious/compromised device that *has* the password | Full peer capabilities |
| A5 | Other local user on the same machine | Can run `ps`, read `/proc`, list files |

Out of scope: a compromised local account of the same user (can read the
clipboard directly), physical access, malware on a peer, X11 itself (any X11
client can read the clipboard — that is X11's design), traffic analysis of
message sizes/timing, and the internet (LAN only by design).

## 4. What is protected, and how

| Threat | Mitigation | Verified by |
|---|---|---|
| A1 reads clipboard content | AES-256-GCM, key from Argon2id(password) → HKDF | crypto tests |
| A1/A2 guess the password offline from a capture | Argon2id, 64 MiB, t=3, p=4 (~43 ms/guess measured on dev CPU; was 230 ns with SHA-256) | benchmark, DECISIONS M1.2 |
| A2 modifies a message or its header (format, sender, timestamp) | GCM tag over ciphertext + AAD (version, sender, timestamp, format) | AAD tests, mutation-checked |
| A2 replays a captured message | Authenticated timestamp (±60 s) + bounded seen-nonce cache, checked after authentication | replay tests; daemon-level e2e |
| A2 forges a peer announcement / hijacks a peer entry | Beacons are HMAC-signed (HKDF-separated key) with a freshness window | discovery tests incl. real UDP |
| A2 makes us dial an arbitrary host | We dial the beacon's *source IP* and only take the port from the beacon | discovery test |
| A2 exhausts memory/goroutines/fds | 32 conns total, 4/IP, token bucket per IP, absolute 5 s frame deadline, frame buffer grows only with received bytes, 10 MiB frame ceiling, 1 KiB beacon cap, 64-peer cap | hostile-peer tests |
| A2 crashes the daemon with malformed input | Bounds-checked parsers, fuzzed (frame, beacon, decrypt) | fuzz runs, daemon e2e |
| A5 reads the password from `ps` / `/proc` | `-password-file` (0600, owner-checked) or stdin; `-password` deprecated with a warning | secret tests |
| Clipboard/password in logs | Audit + static AST tripwire + daemon e2e sentinel check | logaudit test |

### Protocol v3 header (M3)

The 16-byte message header is sent in the clear because the receiver needs the length and type before it can decrypt.
It is **authenticated**: the exact bytes are the AEAD's associated data, so changing the version, type, flags, format or
length (or relabelling a text clip as an image, or a clip as a fetch) makes decryption fail; every header bit is tested.
What an eavesdropper (A1) now additionally learns: the message type and the clipboard format (for example "an image
was copied"), on top of the sizes and timing they could already see. Header parsing is a new hostile-input surface and is
fuzzed (`FuzzParseHeader`, `FuzzReadMessage`); lengths are checked before any allocation. A peer on another protocol
version is reported to the operator from an authenticated beacon, so the report cannot be forged by a stranger.

## 5. What is NOT protected (read this)

1. **Anyone with the password is fully trusted (A4).** No per-device
   authorization; the sender id in a message is a *label* any holder can forge.
2. **No revocation.** Removing one device means changing the password on all.
3. **No forward secrecy (A3).** A leaked password decrypts every previously
   recorded message, because the key derives from the password alone.
4. **Weak password = weak security.** The Argon2id salt is a fixed application
   constant (peers only share the password), so an attacker can precompute one
   guess table valid against every ClipShare user with the same password.
   Argon2id makes each entry expensive but a short/common password is still
   guessable. **Use 20+ random characters.** Documented in DECISIONS M1.2.
5. **Replay window after a receiver restart.** The seen-message cache is in
   memory; after the *receiver* restarts, a capture younger than 60 s can be
   replayed once (test `TestKnownLimitationReceiverRestartReopensWindow`).
6. **Clock skew >60 s breaks sync** between two machines (deliberately loud).
   Machines need roughly correct time (NTP).
7. **Beacon replay.** A genuine beacon re-sent from another host within 60 s
   makes us send (encrypted) messages to that host for ~3 s and makes the real
   peer miss them. It cannot read or inject clipboard content.
8. **Metadata is visible to A1**: that ClipShare is in use, node ids, TCP ports,
   message sizes and timing, and which hosts talk to which.
9. **Availability under a distributed LAN flood.** Per-IP limits stop one host;
   many hosts can still keep the 32 slots busy. A LAN attacker can jam a LAN
   anyway.
10. **The password is in process memory** and in the password file (mode 0600, owner-checked). A same-user attacker can read both. It is never on
    the command line: the `-password` flag has been removed.
11. **No protection against a hostile X11 client** reading or writing the
    clipboard locally, and the daemon writes remote text into the clipboard
    unconditionally: a *legitimate* peer (or A4) can put dangerous text there
    (e.g. a shell command). Treat pasted content as untrusted.
12. **Images are decoded by the application you paste into.** The daemon validates a PNG's signature and declared size
    (at most 32768 px a side, 100 megapixels) and never decodes pixels, but a malicious image from a password holder
    still reaches whatever application pastes it; image decoder bugs are that application's. Treat pasted images like pasted text: untrusted.
13. **Conflict resolution trusts wall clocks.** The newest copy time wins, so a password holder with a clock up to 60 s
    ahead (the most a receiver accepts) wins every simultaneous-copy conflict, and an honest machine with a fast clock
    wins more often. It cannot be used to read or forge anything beyond what a password holder can already do.
14. **Debounced pull lets a password holder cost a receiver one pending fetch.** An announced item that is never served,
    or served slowly, ties up at most one fetch per receiver for the 20 s reply timeout; announcements above
    `max_payload_size` are refused before any fetch, and serving is capped at 4 concurrent fetches.
15. **The copy time inside the seal is not visible to a passive observer**, but the message type (clip/ref/fetch/data), the
    format and the size are, as in the header section above.
16. **Acks are sealed and only follow authentication.** A rejection reply is sent only after the message authenticated, so it is never an oracle for
    the password, and an attacker without the password cannot forge one to make a sender believe its copy was refused. A password holder can still
    send false acks (they are fully trusted), which can make a sender log a misleading warning.
17. **Warnings can be provoked by a LAN host.** Beacons that fail authentication and over-limit frames are reported at WARN, throttled (one line per
    host and kind per interval, bounded memory). A stranger can therefore cause a log line, not more.

## 6. Assumptions

- The password was chosen with high entropy and distributed out of band.
- System clocks are within ~60 s of each other.
- `crypto/rand` is healthy (nonce uniqueness depends on it).
- All peers run the same wire protocol version (3); peers of earlier versions cannot interoperate.

## 7. Future work that would change this model

Noise_XX with per-device static keys and human-verified pairing would remove
items 1–3 (per-device identity, revocation, forward secrecy) and the shared
password brute-force surface. It is explicitly out of scope for v2.0.0.

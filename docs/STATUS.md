# ClipShare — Status and Handoff

Written at the end of milestone M2.5 (2026-10-01), updated after M2.6 and during M3 (2026-10-03) so a fresh session can start cold.
**Source of truth order when documents disagree: the code, then this file, then `docs/DECISIONS.md`
(the append-only engineering log with the reasoning), then the README.** The README was wrong twice
in this project's history; a test (`cmd/clipshare/readme_test.go`) now checks its flag/key/default
claims against the code, but prose claims are still on trust.

## 0. Orientation

ClipShare is a peer-to-peer, **LAN-only** clipboard sync daemon in Go (`github.com/Brijesh-Thakkar/clipshare`).
Linux/X11 only (clipboard via `xclip`; also works through XWayland), **text only**, CGO-free,
Go 1.25+. Security model: **shared password** (everyone holding it is fully trusted); not Noise, not
per-device identity.

**Repository state.** Nothing has ever been pushed from the work described here. `main` is untouched at
`240fd92` (equal to `origin/main`). All work is on **stacked local branches**, each built on the previous
one, so the newest branch contains everything:

`main` ← `baseline/m0-verify` ← `hardening/m1-security` ← `feat/m1.5-config` ← `chore/pre-m2-cleanups`
← `feat/m2-systemd` ← `feat/m2.5-sync-cleanup` (~50 commits ahead of `main`) ← `feat/m2.6-weak-tests` ← **`feat/m3-wire-format`** (current, M3 in progress).

The owner reviews, merges and pushes. `pkg/ipc/` and `pkg/storage/` exist as **empty, untracked
directories** (placeholders; `ipc` is the unbuilt M6 prerequisite).

**Dev machine (what "tested here" means).** Ubuntu with GNOME on Wayland (XWayland), Go 1.26, systemd
259, an Intel i5-13420H. No passwordless `sudo`; the user is in the `docker` group; **AppArmor restricts
unprivileged user namespaces** (`kernel.apparmor_restrict_unprivileged_userns=1`); `Xvfb` and `bwrap`
are installed; no internet from the sandbox. One machine only: **no real two-machine test has ever
been run.**

## 1. What each package actually does today

Data path: `xclip` poll → `sync.Engine` (hash/dedupe) → `sync.Dispatcher` (send or hold) → `newSender`
(encrypt once, fan out) → `transport.Send` (one TCP connection per item) → peer's `transport.Server`
(limits) → `protocol.ReadFrame` → `crypto.Cipher.Decrypt` (auth + replay) → `Engine.OnRemoteItem` →
`xclip -i`. Discovery runs alongside: HMAC-signed UDP broadcast beacons feed a peer registry.

| Package | What it does now |
|---|---|
| `cmd/clipshare` | Daemon. `flags.go`: `parseOptions` resolves **defaults < YAML < explicit flags** using `flag.FlagSet.Visit` (so "unset" ≠ "zero"). `main.go`: parse → logging → `sdnotify.New()` (removes `NOTIFY_SOCKET` from env) → prerequisites (`DISPLAY`, `xclip`) → password → **Argon2id once** → engine, TCP server (limits), registry (authenticated, wired to the dispatcher), workers → `READY=1` → wait → `STOPPING=1`. `password.go`: `-password-file` (preferred) / deprecated `-password`. `logging.go`: `log/slog` default handler (the std `log` is routed through it at INFO); under journald (`JOURNAL_STREAM`) lines get `<N>` syslog priorities and no timestamp; `fatalf` exits 1 (retryable), `fatalConfig` exits **78** (EX_CONFIG, not retryable). `sender.go`: encrypts once per send (fresh timestamp/nonce), delivers the same ciphertext to every peer concurrently, returns the success count. `rejectlog.go`: throttled (1/5 s) log of refused connections. Tests include an AST tripwire that fails the build if any `log`/`slog`/`fatalf` call references payload or secret identifiers, and the README-vs-flags test. |
| `pkg/clipboard` | `Format` (string; **only** `text/plain;charset=utf-8`), `Item{Data, Format}`, `Clipboard` interface. `X11Clipboard` shells out to `xclip -selection clipboard -o/-i`, text only; one process spawned per poll (default every 500 ms). Coverage is 47.5% because real-xclip tests skip without a display. |
| `pkg/config` | `Config` fields/YAML keys/defaults: `listen_addr` `:9090`, `bcast_addr` `255.255.255.255:9999`, `bcast_listen` `:9999`, `poll_interval` 500ms (50ms–1h), `max_payload_size` 10481664 (= 10 MiB frame ceiling − `WireHeadroom` 4096), `log_level` `info`. Addresses are fully parsed (port 1–65535; UDP sockets IPv4-only; broadcast host must be an IP literal). **Rejects** unknown keys, multiple YAML docs, non-map roots, files >64 KiB, world-writable files, and any `password`/`passphrase`/`secret`/`key`/`psk` key (error points at `-password-file`). Default path honours an absolute `XDG_CONFIG_HOME`, else `~/.config/clipshare/config.yaml`; a missing default file means "run on defaults". Returns no config on any error. |
| `pkg/crypto` | `Cipher`: password -> **Argon2id** (64 MiB, t=3, p=4, ~43 ms measured) with a **fixed application salt** -> master key -> **HKDF-SHA256** sub-keys (message key; beacon-auth key; labels still read "v2" and name purposes, not the protocol version). `Seal`/`Open`: sealed body `sender(8) || timestamp(8) || nonce(12) || ciphertext || tag(16)` (`SealOverhead` = 44); **AAD = the 16 header bytes verbatim || sender || timestamp**, so every header bit is authenticated. **Replay protection after authentication:** timestamp within +/-60 s and a bounded (4096) seen-(nonce,sender) cache that fails closed when full. `BeaconAuth`: HMAC-SHA256. The receive side is stateful: one `Cipher` per process. |
| `pkg/discovery` | UDP broadcast beacons `{id, addr, proto, ts, mac}` every 3 s; peers expire after 10 s. Beacons are HMAC-signed (the protocol version is covered by the MAC) with a ±60 s freshness window; an **authenticated beacon from another protocol version (including a pre-v3 peer) is not registered but is reported via `SetOnIncompatible`** (daemon: WARN, throttled, "upgrade all peers"); parser caps (1 KiB datagram, 128-byte fields, no control chars); table cap 64. A peer's address host is taken from the packet **source IP** (only the port comes from the beacon). **Peers are keyed by address**: a restarted peer (new random id, same address) replaces its stale entry. `SetOnNewPeer` fires, outside the registry lock, for a new/returning/restarted address. |
| `pkg/protocol` | **Wire protocol v3** (spec: `docs/WIRE.md`). Fixed 16-byte plaintext header: magic `CLSH`, version 3, message type, flags(16), format id(16), reserved(16, must be 0), length(32). Flags **fail closed** (reserved for compression, stream semantics, and a key-mode nibble for future Noise pairing; none accepted yet). Types: `clip` implemented; `ref`/`fetch`/`data` defined for lazy transfer but not implemented. Formats: text, png, html (reserved, unsupported). `ReadMessage` checks the declared length against the limit before reading and grows the buffer with bytes received; `WriteMessage` refuses to emit a header it would itself reject. Every refusal is a distinct error (bad magic, pre-v3 frame, other version NEWER/OLDER, unsupported flags, ...). |
| `pkg/transport` | `Server`: one message per connection; the `Handler` receives `(remote net.Addr, protocol.Message)`. `Limits` enforced before any crypto: 32 concurrent connections, 4 per source IP, token bucket 5/s (burst 20) per IP, absolute 5 s read deadline, configurable max body, bounded source table (4096). `Limits.OnFrameError` reports every admitted connection that yields no valid message, with the specific error. `Send(ctx, addr, protocol.Message)`: 5 s dial/write timeouts. |
| `pkg/sync` | `Engine`: polls (injectable ticker for tests), SHA-256 dedupe, echo suppression for remote writes (`OnRemoteItem`). **`Dispatcher`**: sends a local copy now if any peer is reachable, otherwise **holds one item (latest wins) for 30 s** and sends it when the registry reports a new peer; "delivered" means reached ≥1 peer; sends and holds share one lock so an older item can never land after a newer one. |
| `pkg/secret` | Loads the password from a file (must be a regular file, owned by the current user, no group/other bits, ≤4 KiB, checked on the opened descriptor) or stdin (`-`). Injectable uid/stdin. |
| `pkg/sdnotify` | stdlib-only `sd_notify`: `Ready`/`Stopping`/`Status`; no-op outside systemd; reads then unsets `NOTIFY_SOCKET`; accepts absolute-path and `@abstract` sockets only; strips newlines from status text. |
| `pkg/wire` | The only place that joins `clipboard.Item`, the v3 header and the sealed body: `SealItem` (states the body length in the header, binds the header into the sealed body) and `OpenItem` (refuses non-clip types, maps format ids, authenticates header+body, applies replay checks). The engine and dispatcher stay format-agnostic. |
| `deployments/systemd/` | `clipshare.service` (**user** unit, `Type=notify`, `LoadCredential=` password, `Restart=on-failure`, `RestartPreventExitStatus=78 243`, sandboxing), `install.sh` (install/uninstall/status; refuses root; requires a 0600 password file; never overwrites it), `systemd-test.sh` (36 checks against the real user manager + private Xvfb + a guard shim that makes touching the real clipboard impossible). |
| `scripts/` | `lan-test.sh` — two-real-machine smoke test (GATE A), **never run**. `netns-test.sh` — two daemons in network namespaces with a virtual switch + a negative control that builds the pre-fix commit (`d19e27f^`) and must fail on it; needs root; validated only inside a privileged container. |
| `test/e2e` | Multi-node loopback tests; a **real-daemon process test** (hostile TCP/UDP input, replay, secrets-in-logs, exit codes, journald prefixes, early-copy delivery, sd_notify via a fake socket); install-script tests. |
| CI (`.github/workflows/go.yml`) | gofmt check, vet, build, `-race` tests under `xvfb-run`, linux/amd64 + darwin/arm64 build check (darwin builds but cannot work: X11-only), and a **non-blocking** netns job (unverified on GitHub runners; remove `continue-on-error` after one green run). |

**Wire summary today (v3, BREAKING vs earlier builds):** `[16-byte header][sealed body]` over one TCP connection per message (`docs/WIRE.md`); beacons are signed JSON over UDP broadcast. Coverage snapshot (not a target): cmd 46.0%, clipboard 47.5%,
config 96.0%, crypto 87.2%, discovery 90.0%, protocol 84.4%, sdnotify 91.7%, secret 84.8%, sync 93.7%,
transport 86.2%.

## 2. Milestones completed (with tags)

| Milestone | Tag (branch) | What |
|---|---|---|
| (original) | `v1.0.0` | Pre-existing tag from before this work; the unhardened v1. |
| M0 baseline | `m0-baseline` (`baseline/m0-verify`) | Verified build/test/race/vet; inventory in `DECISIONS.md`; fixed the beacon advertising `:9090` (peers dialed themselves), a tracked binary, `.gitignore`, CI Go version; LAN test script. |
| M1 security | `m1-security-hardening` (`hardening/m1-security`) | README claims corrected; `-password-file`; Argon2id+HKDF; AAD; nonce analysis; replay protection; hostile-peer limits; authenticated beacons; failure-path and daemon-level tests; log audit + tripwire; fuzzing (4 targets × 2 min, no findings); `THREAT_MODEL.md`, `SECURITY.md`. |
| M1.5 config | `m1.5-config` (`feat/m1.5-config`) | `pkg/config` wired into `main`; flags reconciled (`-config`, `-log-level`, `-max-payload-size` now real); validation; README rewritten and tested against the code; fatal-error-at-every-log-level fix. |
| Pre-M2 cleanups | no tag (`chore/pre-m2-cleanups`) | `lan-test.sh` modernised; MIT `LICENSE`; accurate `SECURITY.md`; netns harness with negative control + CI job. |
| M2 systemd | `m2-systemd` (`feat/m2-systemd`) | User unit, installer, real-systemd test; exit-status design (78/1); journald priorities; startup prerequisite checks. |
| M2.5 sync cleanup | `m2.5-sync-cleanup`, **`m2.5-complete`** (`feat/m2.5-sync-cleanup`) | Deterministic `pkg/sync` tests (injected ticker); early-copy hold/deliver (`Dispatcher`); one registry entry per address; sd_notify/`Type=notify`; structural clipboard guard in the systemd test. `m2.5-complete` is the final tag (includes this file). |

| M2.6 weak tests | `m2.6-weak-tests` (`feat/m2.6-weak-tests`) | The six absence-after-sleep tests rewritten around observed events, each shown falsifiable; `transport.Limits.OnFrameError` added so rejected frames are observable; `go test -race -count=20 ./...` stable. |

| M3 wire format + images | _in progress_ (`feat/m3-wire-format`) | **Done:** step 1 (v3 header, AAD, `pkg/wire`, beacon version, specification `docs/WIRE.md`) and step 2 for those paths (observable rejection events). **Not started:** steps 3-10 (format enum use, X11 image I/O, change detection / re-copy, polling-cost benchmark, lazy transfer, binary dedupe, conflict resolution, e2e/netns image tests). **Paused for owner review at the end of step 1; see the OPEN QUESTIONS in `DECISIONS.md`.** |

**Untouched:** M4 (compression — **GATE C**: show measurements first, owner
decides), M5 (open-source hygiene: CONTRIBUTING, CODE_OF_CONDUCT, CI coverage/arm64, `docs/MEASUREMENTS.md`),
M6 (tray app — **GATE D**: likely defer; needs an IPC channel first).

## 3. Open deferred findings (all in one place)

Details and reasoning live in `docs/DECISIONS.md`; this is the index.

**Tests**
1. ~~Six sleep-then-assert-absence tests~~ — **closed in M2.6** (commits `f7aed8b`..`5f5e0da`): each now waits for an
   observed rejection event and was shown to fail when its protection is broken; the old replay test was demonstrated to
   pass falsely against a slow daemon with broken replay protection. Rule to keep: never assert absence after a wait.
2. `test/e2e` uses real tickers/sockets and polling; fine so far, the first place to look if CI flakes.
3. Fuzzing was 2 minutes per target; run hours before a release.

**Behaviour / UX**
4. **Open question:** the 30 s hold TTL is an unmeasured judgement call; an item that expires is silently
   gone. Revisit with real-world data.
5. **UX papercut:** re-copying *identical* text is not detected as a new copy (polling). The M3 header can
   carry a per-copy sequence/timestamp, but detecting a re-copy needs backend support (X11 `TIMESTAMP`
   target, XFixes events, or Wayland events); see `DECISIONS.md` for what was and was not verified.
6. Peers that appear after a copy was already delivered to someone else do not receive it (by design).
7. The watcher swallows all clipboard read errors silently, so a broken `xclip` mid-run is invisible.
8. `sendBeacon` ignores resolve/send errors (config validation catches most bad values at startup).
9. ~~`transport.Server`'s handler lacks the peer address~~ — fixed in M3 (handler receives the remote address; logs include `remote`).
10. `-password` (deprecated, leaks via `ps`/history) is still accepted; removal is planned for "a later release".

**Security limitations (accepted for the shared-password model; see `THREAT_MODEL.md`)**
11. No per-device identity/revocation, no forward secrecy; the Argon2id salt is a fixed constant, so
    password strength is critical (README says 20+ random characters).
12. After a *receiver* restart a capture younger than 60 s can be replayed once (pinned by a test);
    a genuine beacon replayed from another host within 60 s can briefly displace a peer entry.
13. Clock skew over 60 s between machines makes messages fail (loudly).
14. With `LoadCredential=`, systemd copies the password file regardless of its mode, so the 0600 rule
    on the source is enforced only at install time.

**Packaging / process**
15. `golang.org/x/crypto` is pinned to v0.45.0 because newer releases raise the module's Go minimum to 1.26.
16. A binary release must ship dependency licence notices (M5).
17. CI: darwin cross-compile is meaningless (X11-only backend); no coverage upload or arm64 matrix yet (M5).
18. `STATUS=` in `systemctl status` is not refreshed; there is no watchdog (`WATCHDOG=1`).
19. Release/handoff hygiene: `pkg/ipc` and `pkg/storage` are empty untracked dirs.

**Owner action items (not code)**
- Enable **private vulnerability reporting** on the GitHub repo, then edit `SECURITY.md` per its TODO comment.
- Run **GATE A** (below). Review, merge and push the stacked branches (nothing is pushed).

## 4. Everything still unverified

| Not verified | Why / what exists |
|---|---|
| **GATE A: real two-machine operation (DEFERRED, no second machine)** | `scripts/lan-test.sh` is ready (generates a throwaway 0600 secret, checks clocks/commit/firewall, `set`/`get` helpers) but has **never run on real hardware**. M1's breaking crypto, the config rewrite and the discovery fix all sit on top of it. **`lan-test.sh` must pass on two real machines before any release tag.** |
| What the netns harness cannot show | Wi-Fi client isolation, real router/AP broadcast handling, consumer firewalls, NAT, MTU/loss, cross-OS interop, real clock skew. It was only run inside a privileged container (never with host `sudo`), and the CI job is unproven on GitHub runners. A stock-image container run is unverified. |
| Logout/login persistence, reboot | Needs a real session (testing would end the owner's). Manual checklist is in the README. |
| Other desktops / compositors | Only GNOME-on-Wayland/XWayland (Ubuntu) was ever the environment; the daemon was exercised against a **private Xvfb** and a stub `xclip`, never against real apps on the real desktop clipboard. Pure-Xorg, KDE, sway, i3, and native-Wayland apps are untested. |
| Mount-namespace sandboxing | `ProtectSystem`, `ProtectHome`, `ProtectProc`, `ProcSubset`, `ProtectHostname`, `ProtectKernelTunables`, `ProtectControlGroups` are **accepted but silently ignored** by this machine's user manager (AppArmor blocks user namespaces). Not verified as enforced anywhere; a `bwrap` emulation shows the daemon only needs read access. Seccomp/NNP directives **are** verified enforced. |
| systemd versions | Tested on 259 only; the "≥ 250" claim for `LoadCredential=`/`%d` in user units is from documentation, not tested. |
| Performance | The only measurements: Argon2id (~43 ms), SHA-256 (~230 ns/guess), fuzz throughput, test timings. No latency, CPU or polling-cost benchmarks yet (M3 item 4 must produce them). Argon2id on low-end hardware (Raspberry Pi) not measured. |

## 5. Standing project rules

**Engineering rules**
- **Never log clipboard contents** at any level; metadata only (size, peer address, format, reasons). Same for
  passwords and keys. Enforced by an AST tripwire test and by the daemon process test (sentinel strings).
- **Never invent cryptography.** stdlib `crypto/*` and `golang.org/x/crypto` only, used as documented.
- **Treat every LAN peer as hostile.** Discovery is not authentication; beacons and frames are unauthenticated input.
- **Validate before allocating.** Every network length is bounds-checked first, and buffers grow with bytes actually received.
- **Do not invent performance numbers.** Distinguish target / measurement / benchmark / acceptance criterion; record real output.
- Wrap errors with context; honour `context.Context` everywhere; no goroutine may outlive its context.
- Honour earlier design decisions: simple explicit wire format (no protobuf unless a benchmark proves it necessary);
  **lazy transfer** for large payloads (send a reference, stream on demand; no eager multi-MB pushes); Noise_XX pairing
  and NFC tap-to-pair are **future work, not to be started**; leave room for them in any header.

**Git and process rules (updated)**
- **Never push.** Commit locally; the owner reviews and pushes.
- **No rewriting of anything pushed, tagged, or already reviewed by the owner.** *Amended 2026-10-01:* I **may** amend
  or reset my **own unpushed, untagged, not-yet-reviewed** commits to repair a mislabeled or partly failed commit,
  provided I say so in the report and note it in `DECISIONS.md`. Never use it to hide a failure.
- One branch per milestone; Conventional Commits (`feat/fix/security/test/docs/chore/perf`); **commit bodies explain WHY**
  (for security fixes: the threat, what an attacker could do before, why this fix closes it).
- `go build ./... && go vet ./... && gofmt && go test -race ./...` must be green **before every commit**; never commit a red tree.
- Failing test first where practical; **mutation-check** security/ordering tests (break the code, watch the test fail);
  prefer a **negative control** for harnesses (prove they can fail).
- Do not delete or rewrite passing tests to make something pass; a genuinely wrong test is fixed in its own commit, explained.
- Dependencies: avoid; if added, say in the commit body why stdlib/x-crypto was insufficient; keep the build CGO-free.
- Breaking changes (flags, config keys, wire format) are called out as BREAKING in the commit and in `DECISIONS.md`.
- A bug outside the current milestone goes into `DECISIONS.md` "Deferred findings" (fixed in its own commit only if CRITICAL).
- Tag the end of each milestone. Keep `docs/DECISIONS.md` append-only with Context / Options / Decision / Why / Consequences.
- **Keep docs in sync with code** in the same or next commit; derive README claims from `clipshare -h`, never memory.

**Safety lessons learned the hard way**
- A test that launches the real program must pin **every** environment variable that selects a real resource. No test may
  touch the owner's real clipboard (the systemd test now enforces this structurally with a guard shim).
- Report what was *accepted* separately from what was *enforced*/*verified*; say "unverified" instead of ticking green.
- **Never assert an absence after a wait.** Wait for an observed event proving the input was processed and rejected; if the
  code emits no such event, add one. Prove every protection test falsifiable by breaking the protection and watching it fail.
- Human gates: **GATE A** deferred; **GATE B** decided (secret file); **GATE C** compression (measure first, owner decides);
  **GATE D** tray app (cost/benefit first, owner decides).

## 6. What M3 needs to do, and why it is a breaking change (step 1 DONE; see the M3 row above)

**Goal:** multi-format support (images first) — but do the **wire format FIRST**, as one deliberate breaking change, before any
feature work piles on.

**Why breaking.** Today the frame is `[u32 len][u8 format][data]` with no magic, version or flags, carrying envelope v2. M3 must
add an explicit header — magic bytes, protocol version, message type, format/MIME indicator, **flags (reserved for compression)**,
payload length, and (per the entries in `DECISIONS.md`) a **per-copy sequence/timestamp** — and a new message type for lazy transfer.
Existing peers cannot parse that, and the new header fields must be bound into the AEAD AAD (today the AAD binds version, sender,
timestamp and the format *string*). So the protocol version is bumped, old/unknown versions must **fail cleanly with a clear error**
rather than misparse, and **all peers must upgrade together** (as with M1). Leave room for Noise_XX and NFC pairing.

**Work list (from the original brief; do in order):**
1. Versioned header + version bump; AAD binding; clean failure for old/unknown versions; update the frame fuzz target for the new parser.
2. Format enum in `pkg/clipboard`: text, image/png, room for HTML/rich text; the sync engine must not care which format it moves.
3. X11 image read/write via `xclip -t image/png`; query `TARGETS` first so you know what is actually on the clipboard.
4. **Polling cost:** hashing multi-MB images every 500 ms tick (and spawning `xclip` per poll) is wasteful; investigate cheap change
   detection (TARGETS, a fingerprint, X11 `TIMESTAMP`, XFixes events) and **benchmark** it with real numbers. This is also the place to solve
   "identical re-copy is not a new copy".
5. **Lazy transfer** above a configurable threshold: send a reference (size, format, content hash, transfer token) and stream bytes on
   demand; handle the peer vanishing mid-transfer; cap concurrent transfers. Decide how it interacts with `Dispatcher` (hold the reference,
   not the bytes?) and with the 10 MiB frame ceiling / `max_payload_size` semantics (`WireHeadroom`, config bounds).
6. Dedupe must be hash-based for binary and must not thrash on large payloads.
7. **Concurrent copies on two machines:** define a deterministic resolution (last-writer-wins by timestamp, or logged conflicts) and test it;
   the header timestamp/sequence is the natural input.
8. Extend e2e (images round-trip, lazy transfer), the netns harness (an image scenario) and `lan-test.sh`; update README, `THREAT_MODEL.md`
   (new parser and transfer-token surface; hostile peers requesting transfers; concurrent-transfer caps), and `readme_test`.

**Constraints that carry over:** no protobuf unless a benchmark proves it necessary; no unbounded queues; validate every new length before
allocating; fuzz every new parser; never log content (image bytes included); keep CGO-free; compression is M4 (GATE C), only reserve the flag bit.

## 7. Cold-start checklist for the next session

```bash
git log --oneline -5 && git tag -l && git status --short        # expect clean, branch feat/m2.6-weak-tests
go build ./... && go vet ./... && gofmt -l . && go test -count=1 -race ./...
go test -race -count=20 ./pkg/sync/...                          # must be stable
./deployments/systemd/systemd-test.sh                           # real systemd + Xvfb (needs a built bin/clipshare)
sudo ./scripts/netns-test.sh --negative-control                 # needs root; or run in a privileged container
```

Read next: `docs/DECISIONS.md` (the "why" for every decision), `docs/THREAT_MODEL.md`, then start M3 on a new branch
(`feat/m3-wire-format`).

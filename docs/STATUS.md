# ClipShare — Status and Handoff

Written at the end of milestone M2.5 (2026-10-01), updated after M2.6 and at the end of M3 (2026-10-03) so a fresh session can start cold.
**Source of truth order when documents disagree: the code, then this file, then `docs/DECISIONS.md`
(the append-only engineering log with the reasoning), then the README.** The README was wrong twice
in this project's history; a test (`cmd/clipshare/readme_test.go`) now checks its flag/key/default
claims against the code, but prose claims are still on trust.

## 0. Orientation

ClipShare is a peer-to-peer, **LAN-only** clipboard sync daemon in Go (`github.com/Brijesh-Thakkar/clipshare`).
Linux/X11 only (data via `xclip` with a 20 s bound per run, change events via the pure-Go `jezek/xgb`; also works through XWayland), **text and PNG images**, CGO-free,
Go 1.25+. Security model: **shared password** (everyone holding it is fully trusted); not Noise, not
per-device identity.

**Repository state.** Nothing has ever been pushed from the work described here. `main` is untouched at
`240fd92` (equal to `origin/main`). All work is on **stacked local branches**, each built on the previous
one, so the newest branch contains everything:

`main` ← `baseline/m0-verify` ← `hardening/m1-security` ← `feat/m1.5-config` ← `chore/pre-m2-cleanups`
← `feat/m2-systemd` ← `feat/m2.5-sync-cleanup` (~50 commits ahead of `main`) ← `feat/m2.6-weak-tests` ← `feat/m3-wire-format` ← **`feat/m3.5-verification-debt`** (current).

The owner reviews, merges and pushes. `pkg/ipc/` and `pkg/storage/` exist as **empty, untracked
directories** (placeholders; `ipc` is the unbuilt M6 prerequisite).

**Dev machine (what "tested here" means).** Ubuntu with GNOME on Wayland (XWayland), Go 1.26, systemd
259, an Intel i5-13420H. No passwordless `sudo`; the user is in the `docker` group; **AppArmor restricts
unprivileged user namespaces** (`kernel.apparmor_restrict_unprivileged_userns=1`); `Xvfb` and `bwrap`
are installed; no internet from the sandbox. One machine only: **no real two-machine test has ever
been run.**

## 1. What each package actually does today

Data path: XFixes change event (or an `xclip` poll as fallback) → `sync.Engine` (hash/dedupe, copy stamp) →
`sync.Dispatcher` (send or hold) → `pullService.seal` (inline `clip`, or a `ref` + stored snapshot above `pull_threshold`) →
`newSender` (seal once, fan out) → `transport.Send` (one TCP connection per message) → peer's `transport.Server` (limits) →
`wire.OpenItem` (auth + replay + validation) → `Engine.ApplyRemote` (newest copy wins) → `xclip -i`. For a `ref` the receiver's
`sync.Puller` waits `pull_settle`, fetches only the latest announcement with `transport.Request` and applies the verified item. Discovery runs alongside: HMAC-signed UDP broadcast beacons feed a peer registry.

| Package | What it does now |
|---|---|
| `cmd/clipshare` | Daemon. `flags.go`: `parseOptions` resolves **defaults < YAML < explicit flags** using `flag.FlagSet.Visit` (so "unset" ≠ "zero"). `main.go`: parse → logging → `sdnotify.New()` (removes `NOTIFY_SOCKET` from env) → prerequisites (`DISPLAY`, `xclip`) → password → **Argon2id once** → engine, TCP server (limits), registry (authenticated, wired to the dispatcher), workers → `READY=1` → wait → `STOPPING=1`. `password.go`: `-password-file` (preferred) / deprecated `-password`. `logging.go`: `log/slog` default handler (the std `log` is routed through it at INFO); under journald (`JOURNAL_STREAM`) lines get `<N>` syslog priorities and no timestamp; `fatalf` exits 1 (retryable), `fatalConfig` exits **78** (EX_CONFIG, not retryable). `sender.go`: encrypts once per send (fresh timestamp/nonce), delivers the same ciphertext to every peer concurrently, returns the success count. `rejectlog.go`: throttled (1/5 s) log of refused connections. Tests include an AST tripwire that fails the build if any `log`/`slog`/`fatalf` call references payload or secret identifiers, and the README-vs-flags test. |
| `pkg/clipboard` | `Format` (text, `image/png`, HTML reserved), `Item{Data, Format}`, the backend-neutral `Clipboard{Formats, Read, Write}` interface, optional `Notifier{Changes}` (opaque `Change{Token}`, no X11 vocabulary), and `Validate` (PNG signature + IHDR dimensions, no pixel decoding). `pkg/clipboard/x11`: xclip subprocesses for data (`TARGETS` first, size-capped reads, stderr classified) and `jezek/xgb` XFixes selection events for change notification (own-write filter, coalescing); `Display` field pins a private display for tests. |
| `pkg/config` | `Config` fields/YAML keys/defaults: `listen_addr` `:9090`, `bcast_addr` `255.255.255.255:9999`, `bcast_listen` `:9999`, `poll_interval` 500ms (50ms–1h), `max_payload_size` 10481664 (= 10 MiB frame ceiling − `WireHeadroom` 4096), `log_level` `info`. Addresses are fully parsed (port 1–65535; UDP sockets IPv4-only; broadcast host must be an IP literal). **Rejects** unknown keys, multiple YAML docs, non-map roots, files >64 KiB, world-writable files, and any `password`/`passphrase`/`secret`/`key`/`psk` key (error points at `-password-file`). Default path honours an absolute `XDG_CONFIG_HOME`, else `~/.config/clipshare/config.yaml`; a missing default file means "run on defaults". Returns no config on any error. |
| `pkg/crypto` | `Cipher`: password -> **Argon2id** (64 MiB, t=3, p=4, ~43 ms measured) with a **fixed application salt** -> master key -> **HKDF-SHA256** sub-keys (message key; beacon-auth key) whose labels are **bound to the protocol version** (`clipshare v3 …`); a v2-labelled beacon key is derived only to recognise old peers. `Seal`/`Open`: sealed body `sender(8) || timestamp(8) || nonce(12) || ciphertext || tag(16)` (`SealOverhead` = 44); **AAD = the 16 header bytes verbatim || sender || timestamp**, so every header bit is authenticated. **Replay protection after authentication:** timestamp within +/-60 s and a bounded (4096) seen-(nonce,sender) cache that fails closed when full. `BeaconAuth`: HMAC-SHA256. The receive side is stateful: one `Cipher` per process. |
| `pkg/discovery` | UDP broadcast beacons `{id, addr, proto, ts, mac}` every 3 s; peers expire after 10 s. Beacons are HMAC-signed (the protocol version is covered by the MAC) with a ±60 s freshness window; an **authenticated beacon from another protocol version (including a pre-v3 peer) is not registered but is reported via `SetOnIncompatible`** (daemon: WARN, throttled, "upgrade all peers"); parser caps (1 KiB datagram, 128-byte fields, no control chars); table cap 64. A peer's address host is taken from the packet **source IP** (only the port comes from the beacon). **Peers are keyed by address**: a restarted peer (new random id, same address) replaces its stale entry. `SetOnNewPeer` fires, outside the registry lock, for a new/returning/restarted address. |
| `pkg/protocol` | **Wire protocol v3** (spec: `docs/WIRE.md`). Fixed 16-byte plaintext header: magic `CLSH`, version 3, message type, flags(16), format id(16), reserved(16, must be 0), length(32). Flags **fail closed** (reserved for compression, stream semantics, and a key-mode nibble for future Noise pairing; none accepted yet). Types: `clip`, `ref`, `fetch`, `data` implemented (the last three are debounced pull); 0x10-0x1F reserved for pairing. Formats: text, png, html (reserved, unsupported). `ReadMessage` checks the declared length against the limit before reading and grows the buffer with bytes received; `WriteMessage` refuses to emit a header it would itself reject. Every refusal is a distinct error (bad magic, pre-v3 frame, other version NEWER/OLDER, unsupported flags, ...). |
| `pkg/transport` | `Server`: one message per connection; the `Handler` receives `(remote net.Addr, protocol.Message)`. `Limits` enforced before any crypto: 32 concurrent connections, 4 per source IP, token bucket 5/s (burst 20) per IP, absolute 5 s read deadline, configurable max body, bounded source table (4096). `Limits.OnFrameError` reports every admitted connection that yields no valid message, with the specific error. `Send(ctx, addr, protocol.Message)`: 5 s dial/write timeouts. `ServeReply`/`Replier` let a handler answer once on the same connection; `Request` sends and reads one reply (length-checked, cancellable). |
| `pkg/sync` | `Engine`: format-agnostic; event mode (via `Notifier`) or polling (injectable ticker/clock), incremental SHA-256 identity, echo suppression for remote writes, **copy stamps and `ApplyRemote`** (newest copy wins; ties by sender label then counter; `Newer` for pre-fetch checks). `Snapshots` (sender: the one latest announced item, 2 min, freed by timer) and `Puller` (receiver: one pending announcement, settle delay, one fetch in flight, cancel on replacement, retry once, observable `PullEvent`s). **`Dispatcher`**: sends a local copy now if any peer is reachable, otherwise **holds one item (latest wins) for 30 s** and sends it when the registry reports a new peer; "delivered" means reached ≥1 peer; sends and holds share one lock so an older item can never land after a newer one. |
| `pkg/secret` | Loads the password from a file (must be a regular file, owned by the current user, no group/other bits, ≤4 KiB, checked on the opened descriptor) or stdin (`-`). Injectable uid/stdin. |
| `pkg/sdnotify` | stdlib-only `sd_notify`: `Ready`/`Stopping`/`Status`; no-op outside systemd; reads then unsets `NOTIFY_SOCKET`; accepts absolute-path and `@abstract` sockets only; strips newlines from status text. |
| `pkg/wire` | The only place that joins `clipboard.Item`, the v3 header and the sealed body: `SealItem`/`OpenItem` (copy metadata inside the seal, future copy times and invalid images refused), and `SealRef`/`OpenRef`, `SealFetch`/`OpenFetch`, `SealData`/`SealGone`/`OpenData` for debounced pull (data accepted only if token, format, size and SHA-256 match the ref). The engine and dispatcher stay format-agnostic. |
| `deployments/systemd/` | `clipshare.service` (**user** unit, `Type=notify`, `LoadCredential=` password, `Restart=on-failure`, `RestartPreventExitStatus=78 243`, sandboxing), `install.sh` (install/uninstall/status; refuses root; requires a 0600 password file; never overwrites it), `systemd-test.sh` (36 checks against the real user manager + private Xvfb + a guard shim that makes touching the real clipboard impossible). |
| `scripts/` | `lan-test.sh` — two-real-machine smoke test (GATE A), **never run**. `netns-test.sh` — two daemons in network namespaces with a virtual switch + a negative control that builds the pre-fix commit (`d19e27f^`) and must fail on it; needs root; validated only inside a privileged container. |
| `internal/xtest` | Test-only X11 clients written against the protocol (an ICCCM selection owner that can force or stall INCR, and a requestor that handles it). Used by `pkg/clipboard/x11` and `test/e2e`. |
| `test/e2e` | GTK 3 tests (`testdata/gtkclip.py`), INCR/stall/unsupported-format/clock-drift daemon tests, opt-in measurements (`CLIPSHARE_MEASURE=1`); multi-node loopback tests; a **real-daemon process test** (hostile TCP/UDP input, replay, secrets-in-logs, exit codes, journald prefixes, early-copy delivery, sd_notify via a fake socket); install-script tests. |
| CI (`.github/workflows/go.yml`) | gofmt check, vet, build, `-race` tests with Xvfb/xclip/GTK required (`CLIPSHARE_REQUIRE_*`), linux/amd64 + linux/arm64 cross-compile, and a **blocking** network-namespace job (installs xclip/xvfb, `NETNS_REQUIRE_X11=1`, with the negative control). The bubblewrap-based no-network test is skipped in CI (bubblewrap is not installed there). |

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

| M3.6 silent failures | `m3.6-silent-failures` (`feat/m3.6-silent-failures`) | Every path that discarded a copy without a log line audited (table in `DECISIONS.md`) and fixed: clock-drift and wrong-password beacons, full peer table, over-limit and unsupported-format copies, unreadable clipboard, held and expired copies, over-limit inbound frames; plus sealed `ack` messages so a sender learns when the receiver refused its copy. README gained "What ClipShare tells you" and the passwords-are-synced note. |
| M3.5 verification debt | `m3.5-verification-debt` (`feat/m3.5-verification-debt`) | INCR proven with foreign owners/requestors (and a stalled-owner hang fixed), GTK 3 producers/consumers and a clipboard-manager model in the e2e suite, Gate A script extended to images and announce/fetch (plus a one-host self-check), fuzzing 65+ min per target, transfer/CPU measurements, clock-drift behaviour documented. See `DECISIONS.md` "M3.5" and `REAL_APPS.md`. |
| M3 wire format + images | `m3-wire-format` (`feat/m3-wire-format`) | v3 header with every bit authenticated, version-bound key labels, copy metadata inside the seal, PNG support with validation, XFixes change events (re-copy papercut fixed, idle CPU measured), format-agnostic engine, newest-copy-wins conflict resolution, **debounced pull** (not lazy transfer), two-daemon e2e image/pull tests, netns image scenarios (written, **not run**). Details: `DECISIONS.md` "M3 steps 3-8 and 10" and "M3 step 9", `WIRE.md`. |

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
5. ~~Re-copying identical text is not seen as a new copy~~ — **fixed in M3** with XFixes events (default); still true
   under `-clipboard-backend xclip` (polling) and on any future backend without change events.
6. Peers that appear after a copy was already delivered to someone else do not receive it (by design).
7. The watcher swallows all clipboard read errors silently, so a broken `xclip` mid-run is invisible.
8. `sendBeacon` ignores resolve/send errors (config validation catches most bad values at startup).
9. ~~`transport.Server`'s handler lacks the peer address~~ — fixed in M3 (handler receives the remote address; logs include `remote`).
10. ~~`-password` (deprecated, leaks via `ps`/history)~~ — **removed** (BREAKING); passing it is an error that names `-password-file`.

**Security limitations (accepted for the shared-password model; see `THREAT_MODEL.md`)**
11. No per-device identity/revocation, no forward secrecy; the Argon2id salt is a fixed constant, so
    password strength is critical (README says 20+ random characters).
12. After a *receiver* restart a capture younger than 60 s can be replayed once (pinned by a test);
    a genuine beacon replayed from another host within 60 s can briefly displace a peer entry.
13. Clock skew over 60 s between machines makes messages fail (loudly).
14. With `LoadCredential=`, systemd copies the password file regardless of its mode, so the 0600 rule
    on the source is enforced only at install time.

**Added in M3**
- **Debounced pull is not lazy transfer**: receivers fetch after `pull_settle` whether or not anyone pastes. Genuinely lazy
  transfer (receiver owns the X selection, fetches on paste request) is the recorded eventual target.
- Newest-copy-wins trusts wall clocks (bounded to 60 s ahead); a fast clock wins more conflicts.
- `scripts/lan-test.sh` (GATE A) now covers images and announce/fetch (M3.5) but has never run on two real machines (see section 4).
  The netns harness's image scenarios 3-4 are verified (below).
- `jezek/xgb` is the one new dependency; its maintenance risk and the named fallback (polling, or a ~500-line in-tree client)
  are in `DECISIONS.md`. No Wayland backend exists; the `Clipboard`/`Notifier` interfaces carry no X11 types so one can be added as a sibling.
- The 17-byte copy-metadata prefix and the ref format are v3 wire content; changing them is a protocol change.
- Large PNGs are validated but not decoded; decoder bugs in the pasting application are out of scope (`THREAT_MODEL.md`).

**Found in M3.5 (not fixed; details in `DECISIONS.md`)**
- ~~Clock drift beyond 60 s fails silently; an over-limit copy is silently not synced; an unsupported image format is silently ignored~~ — fixed in M3.6 (each now logs at the default level). Still true: a copied password is synced (documented in the README); GTK rewrites CR/LF to LF in text it serves.

**Packaging / process**
15. `golang.org/x/crypto` is pinned to v0.45.0 because newer releases raise the module's Go minimum to 1.26.
16. A binary release must ship dependency licence notices (M5).
17. ~~CI: darwin cross-compile is meaningless~~ fixed (linux/amd64 + linux/arm64 now); no coverage upload yet (M5).
18. `STATUS=` in `systemctl status` is not refreshed; there is no watchdog (`WATCHDOG=1`).
19. Release/handoff hygiene: `pkg/ipc` and `pkg/storage` are empty untracked dirs.

**Owner action items (not code)**
- ~~Enable **private vulnerability reporting** on the GitHub repo, then edit `SECURITY.md` per its TODO comment.~~ Done 2026-10-08 (owner enabled it; `SECURITY.md` points at the advisory flow).
- Run **GATE A** (below). Review, merge and push the stacked branches (nothing is pushed).

## 4. Everything still unverified

| Not verified | Why / what exists |
|---|---|
| **GATE A: real two-machine operation (DEFERRED, no second machine)** | `scripts/lan-test.sh` now covers the CURRENT wire format (text, 1 MiB text, ~2 MB PNG via announce/fetch + INCR, inline PNGs, a burst) with SHA-256 PASS/FAIL and a `report` with pass criteria, and `scripts/lan-test-selfcheck.sh` runs its whole matrix on one host (passes). It has **never run on real hardware**. M1's breaking crypto, the config rewrite and the discovery fix all sit on top of it. **`lan-test.sh` must pass on two real machines before any release tag.** |
| What the netns harness cannot show | **This is NOT GATE A.** Wi-Fi client isolation, real router/AP broadcast handling, consumer firewalls, NAT, MTU/loss, cross-OS interop, real clock skew, a real desktop and real applications. The harness runs on real root network namespaces (owner's machine, 2026-10-04) but two namespaces on one kernel are not two machines. The CI job is unproven on GitHub runners. |
| ~~Logout/login persistence, reboot~~ | **Verified 2026-10-08 by the owner on their GNOME (Ubuntu) machine: `install.sh install --generate-password` worked (unit active (running), `Type=notify` status shown, the secret arrived as a systemd credential, no ERROR lines); logout/login passed (active after login with a new `InvocationID`, started after the login); reboot passed (active, new `InvocationID`, no ERROR lines).** `Linger=yes` was set on that account: the user manager survived the logout, yet the service stopped and restarted with the new session, as designed (it is bound to the graphical session). **Still untested: a system with `Linger=no`, and any other desktop.** |
| Other desktops / compositors | Only GNOME-on-Wayland/XWayland (Ubuntu) was ever the environment; the daemon was exercised against a **private Xvfb** and a stub `xclip`, never against real apps on the real desktop clipboard. Pure-Xorg, KDE, sway, i3, and native-Wayland apps are untested. |
| Mount-namespace sandboxing | `ProtectSystem`, `ProtectHome`, `ProtectProc`, `ProcSubset`, `ProtectHostname`, `ProtectKernelTunables`, `ProtectControlGroups` are **accepted but silently ignored** by this machine's user manager (AppArmor blocks user namespaces); the real install logged `ProtectHostname=yes is configured, but UTS namespace setup is prohibited ... ignoring`. Not verified as enforced anywhere; a `bwrap` emulation shows the daemon only needs read access. Seccomp/NNP directives **are** verified enforced. |
| systemd versions | Tested on 259 only; the "≥ 250" claim for `LoadCredential=`/`%d` in user units is from documentation, not tested. |
| Performance | Measured on one machine (i5-13420H, Xvfb, loopback) in `docs/MEASUREMENTS.md`: polling tick cost, idle CPU/RSS, large-image transfer latency inline and via announce/fetch, CPU of events vs polling under activity. **Not measured:** real LAN/Wi-Fi bandwidth and latency, behaviour on slow links, real-application load, Argon2id on low-end hardware. |
| ~~Scenarios 3-4 of the netns harness~~ | **Verified 2026-10-04 on real root namespaces (owner's run): scenarios 1-4 and the negative control all pass.** Scenarios 3-4: two nodes with separate network stacks AND separate X servers (verified over the daemon's own connection route by `xprobe`), text and PNG both ways byte-identical, 1 MiB text, announce/fetch (both nodes served fetches) and inline, no WARN lines. They were first failing because of two stacked HARNESS defects (a shared X socket file, then an isolation check that could not see namespaced sockets), not daemon bugs. Still NOT Gate A. |
| Real X applications | **Partly closed in M3.5:** GTK 3 (PyGObject) as producer and consumer, a manager-like program, and foreign INCR owners/requestors are automated. **Still unverified:** Qt applications, Firefox/Chromium, LibreOffice, a real clipboard-manager daemon, real screenshots, any Wayland-native client. Manual checklist: `docs/REAL_APPS.md`. |
| INCR with a real browser/Qt application | INCR itself is proven with a forced foreign owner and with GTK; a browser's or Qt's own INCR behaviour is not. |
| Fuzzing | Closed to the extent of 65 minutes per target, a 125-minute second round and a 32-minute third round on the release commit `ef147bc` (six targets; see `DECISIONS.md` and `RELEASE-SCOPE.md` item 12), no findings. Not closed: nothing fuzzes the transport or the daemon end to end, and corpora are not committed. |

## 5. Standing project rules

**Engineering rules**
- **Never log clipboard contents** at any level; metadata only (size, peer address, format, reasons). Same for
  passwords and keys. Enforced by an AST tripwire test and by the daemon process test (sentinel strings).
- **Never invent cryptography.** stdlib `crypto/*` and `golang.org/x/crypto` only, used as documented.
- **Treat every LAN peer as hostile.** Discovery is not authentication; beacons and frames are unauthenticated input.
- **Validate before allocating.** Every network length is bounds-checked first, and buffers grow with bytes actually received.
- **Do not invent performance numbers.** Distinguish target / measurement / benchmark / acceptance criterion; record real output.
- **Silent failures are bugs (owner rule, 2026-10-04).** This daemon has no UI, so a log line is the only channel the user has. Anything that
  silently discards a copy, or lets a sender believe a copy arrived when it did not, is a bug regardless of whether the code is working as
  designed. Every new path that drops, refuses or skips something must say so at a level the user sees by default (WARN for something to act on,
  INFO for something expected), with the reason and what to do, never with clipboard content, and with a test that the line appears.
- **Cross-process claims need cross-process proof (owner rule, 2026-10-03).** Any claim about behaviour that spans processes
  (the daemon sends X, a peer receives Y, a flag changes what goes on the wire, a service starts) must be proven by a
  daemon-level or e2e test, never by unit tests alone. Three times a unit-level test proved nothing while an e2e test found
  the truth (the six weak tests of M2.6, a mutation check whose mutant never compiled, and a commit claiming the daemon
  announced large items when main.go was never changed).
- **A mutation check only counts if it is shown to compile AND fail.** Record the mutant, that it built, and the specific test that
  failed; a build error or "ok" with a filtered output is not evidence. Check the exit status and the failing test's name,
  never a grep that can hide a compile error.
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

## 6. What M3 delivered, and what comes next

M3 is complete on `feat/m3-wire-format` (tag `m3-wire-format`): the ten steps of the brief map to commits as follows.
Steps 1-2 header, authenticated headers, version-bound keys, observable rejections; 3-4 format-agnostic engine and PNG on
X11; 5-6 XFixes events and the measured polling cost (`docs/MEASUREMENTS.md`); 7 debounced pull (`ref`/`fetch`/`data`,
snapshots, puller, daemon wiring, config, transport replies); 8 binary dedupe; 9 conflict resolution; 10 two-daemon e2e tests
for image round trips, bursts and a vanishing sender, plus netns scenarios 3-4 (unrun).

**Next, in the owner's order:** review and merge; run GATE A; decide GATE C (compression, M4 — measure first: the flags field
already reserves the bits); M5 open-source hygiene; GATE D (tray app, M6, needs an IPC channel). Candidate follow-ups from M3:
genuinely lazy transfer (option (d)), a Wayland backend, extending `lan-test.sh` for images, fuzzing `FuzzOpenPullMessages`
(the authenticated ref/fetch/data parsers; 40 s, 9 M executions, no findings so far) and the header targets for hours before a release.

## 7. Cold-start checklist for the next session

```bash
git log --oneline -5 && git tag -l && git status --short        # expect clean, branch feat/m3.5-verification-debt
go build ./... && go vet ./... && gofmt -l . && go test -count=1 -race ./...
go test -race -count=20 ./pkg/sync/...                          # must be stable
./deployments/systemd/systemd-test.sh                           # real systemd + Xvfb (needs a built bin/clipshare)
sudo ./scripts/netns-test.sh --negative-control                 # needs root; or run in a privileged container
```

Read next: `docs/DECISIONS.md` (the "why" for every decision), `docs/THREAT_MODEL.md`, then branch from `feat/m3-wire-format`
for the next milestone.

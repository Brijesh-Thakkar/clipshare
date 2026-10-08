# ClipShare

[![Go Version](https://img.shields.io/badge/Go-1.25-00ADD8?style=flat&logo=go)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

**ClipShare** is a peer-to-peer clipboard synchronization daemon for local networks (LAN). It discovers peers via UDP broadcast and sends clipboard payloads over TCP, encrypted with a pre-shared password (see the security notice below).

---

## Features

- **Shared-password encryption**: clipboard payloads are encrypted with **AES-256-GCM** using a key derived from a pre-shared password, so plaintext does not cross the network. See the security notice below for what this does and does not protect.
- **Zero-Configuration Discovery**: Automatic peer discovery using local UDP broadcasting. Nodes dynamically enter and exit the peer registry without a centralized server.
- **Text and PNG images**: both sync, validated on send and on receipt. Large items can be announced and fetched on request (**debounced pull**, `-pull-threshold`): copying several large items in a row transfers only the last. It is not lazy transfer; nothing waits for you to paste.
- **Change events**: on X11 the daemon subscribes to clipboard change events (no polling, and re-copying identical content is noticed), falling back to polling by itself.
- **Deduplication Engine**: Built-in state engine to eliminate sync loops and redundant network writes.
- **Flexible Configuration**: Defaults, an optional YAML file, and CLI flags, in that order of precedence. The password is never read from the YAML file.
- **Boundary Protections**: Bounded frame size, connection counts and peer table to limit what a hostile LAN host can consume.

---

## What ClipShare tells you (logs are the only channel)

ClipShare has no window or tray icon: its log (`journalctl --user -u clipshare`, or the terminal) is the only way it can tell you
something went wrong. A copy that is not synced is reported, never dropped in silence. At the default level (`info`) you will see:

| You see | Meaning |
|---|---|
| `the clipboard already held something when the daemon started; it is not synced...` (INFO) | Only copies made **after** ClipShare started are synced. Whatever was on the clipboard at that moment (possibly hours old) stays where it is; copy it again if you want it sent. |
| `no peer is reachable yet; holding the copy...` | Your copy is waiting for another machine to appear (up to 30 s). |
| `a copy was not delivered: no peer appeared in time` (WARN) | The held copy expired: it reached nobody. Check the other machine is running, on this network, with the same password. |
| `a copy was not synced: it is larger than the size limit` (WARN) | Over `-max-payload-size` (default about 10 MB; a 4K screenshot can exceed it). |
| `a copy was not synced: it is in a format ClipShare cannot carry` (INFO) | Only text and PNG images sync; the formats the application offered are listed. |
| `a peer on this network cannot sync with this node: clock mismatch` (WARN) | Another machine's clock is more than 60 s off: enable NTP on one of them. Until then they cannot find each other. |
| `this machine cannot announce itself to peers` (WARN) | The discovery broadcast cannot be sent (no network, or a wrong `-bcast` address), so no other machine will find this one. It repeats at most every 5 minutes while the fault lasts. |
| `a discovery message ... failed authentication` (WARN) | Usually a different password on the other machine. |
| `a peer rejected our copy` (WARN) | The other machine received the copy and refused it; the reason and what to do are in the line. |
| `a message was dropped: it is larger than this node accepts` (WARN) | The sender's `-max-payload-size` is larger than this machine's. |

**Everything you copy is sent to every peer, including passwords.** ClipShare syncs the clipboard as it is; it does not honour the
"do not record this" hints some password managers attach (for example `x-kde-passwordManagerHint`). If you copy a password it goes to
every machine that shares your password. Peers are fully trusted (see the security model above).

---

## Security model (read before use)

ClipShare uses a **shared password**. Every device knows the same password;
there are no per-device identities. See [`docs/THREAT_MODEL.md`](docs/THREAT_MODEL.md)
for the full picture and [`SECURITY.md`](SECURITY.md) to report a vulnerability. To contribute, read [`CONTRIBUTING.md`](CONTRIBUTING.md); everyone taking part is bound by the [`CODE_OF_CONDUCT.md`](CODE_OF_CONDUCT.md).

**What it does:**

- Encrypts and authenticates clipboard messages with AES-256-GCM. The key comes
  from your password via Argon2id (64 MiB, 3 passes), derived once at startup,
  then HKDF.
- Rejects tampered, replayed (timestamp window plus seen-message cache) and
  stale messages, and authenticates peer-discovery beacons with an HMAC.
- Limits connections, message sizes and peers so a hostile LAN host cannot
  easily exhaust the daemon.

**What it does not do:**

- **Anyone with the password is fully trusted.** No per-device authorization
  and no revocation: changing the password re-keys every device.
- **No forward secrecy:** a leaked password decrypts previously captured traffic.
- **Your password must be strong.** The Argon2id salt is a fixed constant (all
  devices share only the password), so a short or common password can be
  guessed offline from a captured message. **Use 20+ random characters.**
- Device clocks must agree to within about 60 seconds.
- Only plain text and PNG images are synchronised, and they are written into your
  clipboard as-is: treat pasted content from any peer as untrusted.
- This version is **not wire-compatible** with earlier versions.
- Behaviour across two real machines has not yet been verified on real hardware.

**The password goes in a file, never on the command line.** The `-password` flag has been **removed** (a breaking change since the original v1.0.0 release): a secret on the
command line is visible to every local user via `ps` and `/proc/<pid>/cmdline`, and stays in your shell history. Passing it is an error that tells you what to do. Use a file:

```bash
umask 077
mkdir -p ~/.config/clipshare
head -c 24 /dev/urandom | base64 > ~/.config/clipshare/password   # same file content on every device
chmod 600 ~/.config/clipshare/password
```

ClipShare refuses to start if the file is readable by group/others or not owned by you.
`-password-file -` reads the password from standard input.

---

## Architecture Overview

```text
+-----------------------------------------------------------------------------------+
|                                   ClipShare Daemon                                |
|                                                                                   |
|  +------------------+         +------------------+         +-------------------+  |
|  |  OS Clipboard    | <-----> |   Sync Engine    | <-----> | Crypto Subsystem  |  |
|  | (X11 today)     |         |  (Deduplication) |         | (AES-256-GCM)|  |
|  +------------------+         +------------------+         +-------------------+  |
|                                                                      |            |
|                                                                      v            |
|  +------------------+                                      +-------------------+  |
|  | UDP Peer Registry | <--- UDP Broadcast Beacons --->     |   TCP Transport   |  |
|  | (Peer Discovery)  |                                      |   (Stream Sync)   |  |
|  +------------------+                                      +-------------------+  |
+-----------------------------------------------------------------------------------+
````

---

## Installation & Prerequisites

### Prerequisites (Linux)

ClipShare talks to the X11 clipboard: it needs an X server (Xorg, or XWayland under a Wayland session) and `xclip`. If `DISPLAY` is not set or `xclip` is missing it
refuses to start and says so. **Tested: Ubuntu with GNOME, Wayland session (XWayland clients), one machine.** Other desktops and compositors are untested, and there
is no native Wayland support: an application that only uses the Wayland clipboard is not seen. Text and PNG images sync; other formats are reported in the log and skipped.

#### Debian / Ubuntu

```bash
sudo apt install xclip
```

#### Arch Linux

```bash
sudo pacman -S xclip
```

---

## Building from Source

Ensure you have **Go 1.25+** installed.

```bash
# Clone repository
git clone https://github.com/Brijesh-Thakkar/clipshare.git
cd clipshare

# Build binary
go build -o bin/clipshare ./cmd/clipshare
```

**Release build, with the version stamped in** (this is what a release uses; `clipshare -version` then reports it):

```bash
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(git describe --tags --always --dirty) -X main.commit=$(git rev-parse --short HEAD) -X main.date=$(date -u +%Y-%m-%dT%H:%M:%SZ)" -o bin/clipshare ./cmd/clipshare
./bin/clipshare -version    # clipshare v2.0.0 (commit abc1234, built 2026-..., go1.26, protocol 3)
```

A plain `go build` works too and reports `dev` and `unknown`. `scripts/build-release.sh [VERSION [OUTDIR]]` builds the linux/amd64 and linux/arm64 tarballs (binary, `LICENSE`, `THIRD_PARTY_LICENSES`, README, changelog, systemd files) and `SHA256SUMS`; it does not tag or publish anything.

---

## Quick Start

Run ClipShare on two or more devices connected to the same local network using a matching pre-shared password:

```bash
./bin/clipshare -listen :9090 -password-file ~/.config/clipshare/password
```

Once launched, copy text on Device A and it is decrypted and applied to Device B's clipboard. On X11 changes are detected by clipboard change events, so there is no polling delay (with `-clipboard-backend xclip`, or if events are unavailable, the delay is up to one `-interval`, 500ms by default) plus network time; large items wait a short settle delay first (`-pull-settle`). Only copies made **after** ClipShare started are synced. `-listen` defaults to `:9090`, so it can be omitted.

---

## Running as a service (systemd, Linux)

ClipShare ships a **user** service, not a system one: clipboard access goes through
`xclip`, which needs your logged-in graphical session (`DISPLAY`, `XAUTHORITY`). A
system-wide service has none of that and could not reach the clipboard. The service
starts with your graphical session and stops when it ends. It needs systemd 250 or newer (the first release with `LoadCredential=` in user units, per systemd's documentation; tested only on systemd 259).

### Install

```bash
CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare
./deployments/systemd/install.sh install --generate-password
```

Run it as your normal user, not with `sudo`. It installs `~/.local/bin/clipshare` and
`~/.config/systemd/user/clipshare.service`, enables and starts the service, and refuses to
continue unless the password file `~/.config/clipshare/password` exists with mode 0600.

- `--generate-password` creates a random password there. **Every device must use the
  same password**: copy that file to your other devices over a channel you trust (for
  example `scp`) and keep it mode 0600. The installer never prints it and never
  overwrites an existing one, so re-running it to upgrade is safe.
- To use your own password instead, create the file first:
  `umask 077; head -c 24 /dev/urandom | base64 > ~/.config/clipshare/password`.
- Optional settings go in `~/.config/clipshare/config.yaml` (see Configuration). The
  password can never be put there.

The password reaches the daemon as a systemd *credential* (`LoadCredential=`): systemd
reads your file and gives the service its own private 0400 copy, so the password never
appears in `ps`, in `/proc/<pid>/environ`, in `systemctl show`, or in the unit file.
Note that systemd, not ClipShare, reads your file: its permissions are checked when you
install, so keep it 0600 afterwards.

Day to day:

```bash
systemctl --user status clipshare
systemctl --user restart clipshare
journalctl --user -u clipshare -f             # live log
journalctl --user -u clipshare -p warning     # only warnings and errors
```

At the default `info` level the log is quiet: start and stop, and the lines described in
"What ClipShare tells you" (copies that were not synced, rejected messages, send failures). For per-message detail set `log_level: debug` in the config file. Logs record
sizes, peer addresses and reasons, never clipboard contents or the password.

### Uninstall

```bash
./deployments/systemd/install.sh uninstall           # keeps your password and config
./deployments/systemd/install.sh uninstall --purge   # also deletes them
```

### Desktops other than GNOME

The service needs `DISPLAY` (and normally `XAUTHORITY`) in the systemd *user* environment.
GNOME imports them at login; others may not. If the service exits at once with
"DISPLAY is not set", run this once inside your graphical session, and add it to your
session's startup so it happens on every login:

```bash
systemctl --user import-environment DISPLAY XAUTHORITY WAYLAND_DISPLAY
systemctl --user restart clipshare
```

### Readiness

The unit is `Type=notify`: the daemon tells systemd it is ready (`READY=1`, via the
standard `sd_notify` protocol, implemented with the standard library only) only after its
listener, peer discovery and workers are running. So `systemctl start clipshare` returns
once ClipShare is really serving, `systemctl status` shows `Status: "listening on ..."`,
and a start that fails (bad config, no `DISPLAY`, port in use) is reported as a failed start
instead of "started". Outside systemd the daemon behaves exactly as before.

### Failure behaviour

- The service restarts after a crash or kill (`Restart=on-failure`, 5 s delay, at most 5
  starts per minute).
- It does **not** restart-loop on problems only you can fix: a bad flag or config file, an
  unusable password, a missing `DISPLAY` or `xclip` (exit status 78), or a missing or
  unreadable password file (systemd status 243). It stays `failed`; read the reason with
  `journalctl --user -u clipshare -e`.

### Memory

An idle daemon uses roughly 10 MiB (`systemctl --user status clipshare` shows it as "Memory:"; `MemoryCurrent`). While it derives the key at startup it briefly needs a 64 MiB Argon2id table, and then returns it to the system, so **`systemctl show -p MemoryPeak clipshare` will still read about 70 MB**: that is the startup high-water mark, not what the service keeps. Lowering it would mean weakening the key derivation, which ClipShare does not do. Memory grows while a large image is being transferred (see `docs/MEASUREMENTS.md`).

### Hardening, and what is actually enforced

The unit sets `NoNewPrivileges`, `MemoryDenyWriteExecute`, `RestrictAddressFamilies`,
`RestrictNamespaces`, `RestrictSUIDSGID`, `RestrictRealtime`, `LockPersonality`,
`SystemCallArchitectures`, `ProtectSystem=strict`, `ProtectHome=read-only` and others, and
disables core dumps. Honest caveats, all verified by `deployments/systemd/systemd-test.sh`:

- The first group is enforced through the kernel (seccomp / no-new-privileges) and works
  everywhere. Clipboard sync was tested in both directions with all of it on.
- `ProtectSystem`, `ProtectHome`, `ProtectProc`, `ProcSubset`, `ProtectHostname`,
  `ProtectKernelTunables` and `ProtectControlGroups` need a mount or UTS namespace. A *user*
  service manager can only create one where unprivileged user namespaces are allowed. Where
  they are restricted (for example Ubuntu 24.04 and later, via AppArmor) systemd **accepts
  these settings and silently ignores them**; on a real install it logs, for example,
  `ProtectHostname=yes is configured, but UTS namespace setup is prohibited ... ignoring`.
  That line is expected on such systems, not a fault. The test detects this and says so.
- `ProtectKernelModules`, `ProtectKernelLogs`, `ProtectClock` and a capability bounding set
  are intentionally absent: a user manager cannot apply them (the service would fail with
  status 218), and an unprivileged process has no such capabilities anyway.
- `PrivateTmp` is intentionally off because it can hide the X server's socket on Xorg
  setups.
- If the service ever fails with status 226/NAMESPACE, create a drop-in with
  `systemctl --user edit clipshare` containing `[Service]`, `ProtectSystem=no`,
  `ProtectHome=no`.

### Manual test checklist

The parts that need a real login session cannot be automated safely. After installing:

1. **Start/stop/restart:** `systemctl --user stop clipshare` then `start`, then `restart`;
   `is-active` should report `inactive` then `active` each time, and `start` should return
   only after the daemon is serving (`status` shows `Status: "listening on ..."`).
2. **Crash recovery:** `systemctl --user kill -s KILL clipshare`; within about 5 seconds
   `systemctl --user status clipshare` shows a new main PID and `active (running)`.
3. **Logout/login persistence:** confirm `systemctl --user is-enabled clipshare` says
   `enabled`, log out and back in, then check `is-active` says `active` without you doing
   anything. The service is tied to the graphical session, so it is expected to stop when you
   log out, even with lingering enabled. (Verified once, on GNOME on Ubuntu, with
   `Linger=yes`: the user manager survived the logout, the service still stopped and then
   started again with a new `InvocationID` after login. A system with `Linger=no` has not been
   tried.)
4. **Reboot:** the same check after a reboot and login. (Verified once, same machine: active
   after the reboot with a new `InvocationID` and no `ERROR` lines in that boot's journal.)
5. **Journal sanity:** `journalctl --user -u clipshare -n 30` shows lines such as
   `level=INFO msg="clipshare listening on ..."` with the identifier `clipshare`; the
   `-p warning` filter is empty during normal operation. Copy a distinctive string, wait a
   few seconds, and run `journalctl --user -u clipshare | grep -c "<your string>"`: it must
   be `0`, even with `log_level: debug`.
6. **Bad configuration is not looped:** put `nonsense: 1` in the config file, restart, and
   confirm the service goes to `failed` and stays there (`NRestarts=0`) with the reason in
   the journal. Fix the file and `restart`.
7. **Two real machines:** the service test uses loopback only. Run `scripts/lan-test.sh`
   on two real machines before relying on it.

---

## Compatibility

ClipShare speaks wire protocol **version 3**, a breaking change from earlier builds. All peers on a network must run the same
version: there is no negotiation. A peer on another version is reported in the log ("peer speaks an OLDER protocol ...
upgrade all ClipShare peers") instead of failing silently. The format is specified in [`docs/WIRE.md`](docs/WIRE.md).

---

## Configuration

Settings are resolved in this order, later layers overriding earlier ones:

**built-in defaults → YAML config file → command-line flags**

A flag overrides the file only if you actually pass it; a flag you leave out
never overwrites a value from the file. Invalid values (bad address, port outside
1-65535, interval under 50 ms, unknown log level...) make ClipShare exit at
startup with a message; nothing is half-applied. Run `clipshare -h` for the
authoritative flag list.

### CLI flags

| Flag | YAML key | Default | Description |
| --- | --- | --- | --- |
| `-listen` | `listen_addr` | `:9090` | TCP address to receive clipboard items on (`host:port`, port 1-65535) |
| `-bcast` | `bcast_addr` | `255.255.255.255:9999` | UDP broadcast destination for discovery (IPv4 `ip:port`; use your subnet's broadcast address, e.g. `192.168.1.255:9999`, if the limited broadcast is blocked) |
| `-bcast-listen` | `bcast_listen` | `:9999` | UDP address to listen on for discovery beacons (all peers must use the same port) |
| `-interval` | `poll_interval` | `500ms` | How often the local clipboard is checked when polling (50ms to 1h). Only used with `-clipboard-backend xclip` or when change events are unavailable |
| `-max-payload-size` | `max_payload_size` | `10481664` | Largest clipboard item, in bytes, that is sent or accepted (1 to 10481664: the wire format's 10 MiB frame limit less headroom) |
| `-log-level` | `log_level` | `info` | `debug`, `info`, `warn` or `error` |
| `-clipboard-backend` | `clipboard_backend` | `auto` | How clipboard changes are detected: `auto` uses X11 change events when available (no polling, and copying identical content again is noticed) and falls back to polling; `xclip` always polls every `-interval` |
| `-pull-threshold` | `pull_threshold` | `262144` | Items of at least this many bytes are announced with a small message and sent only when a receiver asks for them (**debounced pull**: copying several large items in a row transfers only the last). `0` sends everything inline. This is not lazy transfer: receivers ask after a short delay, not when you paste |
| `-pull-settle` | `pull_settle` | `2s` | How long a receiver waits for a newer announcement before fetching the latest (100ms to 1m) |
| `-version` | n/a | off | Print the version, commit, build date and wire protocol, then exit |
| `-config` | n/a | see below | Path to a YAML config file |
| `-password-file` | **not allowed in YAML** | none | **A password source is required.** File holding the shared password (mode 0600, owned by you); `-` reads stdin |
| `-password` | n/a | removed | **Removed (breaking).** Passing it is an error that explains what to use instead: `-password-file` |

### Config file

If `-config` is not given, ClipShare reads `$XDG_CONFIG_HOME/clipshare/config.yaml`
(when `XDG_CONFIG_HOME` is an absolute path) or `~/.config/clipshare/config.yaml`.
If that default file does not exist, ClipShare simply runs on defaults. If you pass
`-config` and the file is missing, that is an error.

```yaml
# ~/.config/clipshare/config.yaml  (every key is optional)
listen_addr: "0.0.0.0:9090"
bcast_addr: "192.168.1.255:9999"
bcast_listen: ":9999"
poll_interval: 250ms
max_payload_size: 1048576
log_level: debug
clipboard_backend: auto
```

Rules worth knowing:

- **Unknown keys are an error** (so a typo like `bcast_adr` cannot silently leave a
  setting at its default). The file must be a single YAML mapping, at most 64 KiB,
  a regular file, and not world-writable.
- **The password can never be put in the file.** A `password` (or `passphrase`,
  `secret`, `key`, `psk`) key is rejected with an error. Supply it with
  `-password-file`.

```bash
./bin/clipshare -config config.yaml -password-file ~/.config/clipshare/password
```

---

## Testing

ClipShare includes comprehensive unit tests and an end-to-end (E2E) integration test suite running multi-node clusters on isolated loopback interfaces.

### Run All Tests

```bash
go test -v -race ./...
```

The end-to-end suite needs `Xvfb` and `xclip`, and `python3` with PyGObject (GTK 3) for the tests that use a real toolkit
application (`apt install xclip xvfb python3-gi gir1.2-gtk-3.0`). Without them those tests skip; set `CLIPSHARE_REQUIRE_X11=1` and
`CLIPSHARE_REQUIRE_GTK=1` to make a missing tool a failure instead (CI does). The test that runs the daemon with no network at all needs `bubblewrap`
with working user namespaces (`CLIPSHARE_REQUIRE_BWRAP=1` makes its absence a failure); **CI does not install it, so that test is skipped there** and is only run locally. Opt-in measurements: `CLIPSHARE_MEASURE=1 go test ./test/e2e
-run Measure -v` (see `docs/MEASUREMENTS.md`). What is and is not tested against real desktop applications: `docs/REAL_APPS.md`.

### Network-namespace test (needs root)

Loopback tests cannot tell two machines apart (every address is the same host).
`scripts/netns-test.sh` runs two real daemons in separate network namespaces with
distinct IPs (10.77.0.1 and 10.77.0.2) joined by a virtual switch, and checks
discovery and delivery in both directions. It needs root and never touches your
real interfaces; everything is removed on exit.

```bash
CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare                # as your own user
CGO_ENABLED=0 go build -o bin/xprobe ./internal/xtest/cmd/xprobe       # checks the two X servers are really separate
sudo env "PATH=$PATH" NETNS_REQUIRE_X11=1 ./scripts/netns-test.sh --negative-control
sudo ./scripts/netns-test.sh cleanup                                   # only after a killed run
```

Scenarios 3-4 (images through real `xclip` on a private Xvfb per namespace) need `xclip` and `Xvfb`; without them they are skipped unless
`NETNS_REQUIRE_X11=1` is set, which turns a missing tool into a failure (CI sets it). `--negative-control` builds the pre-fix code from git history
(needs `git` and the Go toolchain, which is why `PATH` is passed through `sudo`) to prove the harness can fail. CI runs this job on every push and pull request.

This is **not** a substitute for testing on two real machines (it cannot cover
Wi-Fi isolation, routers, firewalls or NAT). For that use `scripts/lan-test.sh`, which covers text, images and
large items (announce/fetch) with PASS/FAIL checks (`./scripts/lan-test.sh matrix` prints the steps). The script itself
can be checked on one host with `./scripts/lan-test-selfcheck.sh`.

### systemd service test

`./deployments/systemd/systemd-test.sh` runs the shipped unit under your real systemd user
manager against a private Xvfb display (your real clipboard is never touched) and checks
sync in both directions, the sandbox, secret handling, journal output, restart behaviour and
cleanup. It needs `Xvfb`, `xclip` and `bubblewrap` (optional), and uses loopback ports
29090 and 29999. It is not run in CI. It never touches an installed `clipshare.service`.

### Fuzzing

```bash
go test ./pkg/protocol -run '^$' -fuzz FuzzReadMessage -fuzztime 60s
```
(also `FuzzParseBeacon` in `pkg/discovery`, `FuzzDecrypt` / `FuzzRoundTrip` in `pkg/crypto`, and `FuzzOpenPullMessages` in `pkg/wire`.)

### Run E2E Integration Suite Only

```bash
go test -v -race ./test/e2e/...
```

---

## Project Structure

```text
clipshare/
├── .github/
│   └── workflows/
│       └── go.yml             # GitHub Actions CI pipeline
├── cmd/
│   └── clipshare/             # Daemon entry point (main.go) and its tests
├── benchmarks/                 # idle-cost.sh, idle-rss.sh, compression measurement
├── deployments/systemd/        # user service unit, install.sh, systemd-test.sh
├── docs/                       # DECISIONS.md (engineering log), STATUS.md, RELEASE-SCOPE.md, THREAT_MODEL.md, WIRE.md, MEASUREMENTS.md, REAL_APPS.md
├── internal/xtest/             # test-only X11 clients (selection owner, INCR, probe)
├── pkg/
│   ├── clipboard/             # clipboard interface, formats, image validation
│   │   └── x11/               # X11 backend: xclip for data, XFixes events (jezek/xgb) for changes
│   ├── config/                 # defaults -> YAML -> flags configuration loader
│   ├── crypto/                 # Argon2id + HKDF, AES-256-GCM, replay protection, beacon HMAC
│   ├── discovery/              # authenticated UDP peer discovery registry and beaconing
│   ├── protocol/               # v3 message header and framing (see docs/WIRE.md)
│   ├── sdnotify/               # systemd readiness notifications (stdlib only)
│   ├── wire/                   # joins clipboard items, the v3 header and the sealed body
│   ├── secret/                 # loads the password from a protected file or stdin
│   ├── sync/                   # engine (dedupe, conflict resolution), dispatcher, debounced-pull snapshots and puller
│   └── transport/              # TCP client/server with connection limits
├── scripts/                    # lan-test.sh (two machines), netns-test.sh, build-release.sh, gen-third-party.sh
├── CHANGELOG.md, CONTRIBUTING.md, CODE_OF_CONDUCT.md, SECURITY.md, THIRD_PARTY_LICENSES
└── test/
    └── e2e/                    # Multi-node tests and a real-daemon hostile-input test
```

---

## License

Distributed under the **MIT License**. See [`LICENSE`](LICENSE) for more information.

A ClipShare binary is statically linked and contains third-party code (the Go runtime and standard library, `golang.org/x/crypto`, `golang.org/x/sys`, `gopkg.in/yaml.v3` and the X11 protocol
client `github.com/jezek/xgb`), each under its own licence. Their licence texts are in [`THIRD_PARTY_LICENSES`](THIRD_PARTY_LICENSES), which ships in the repository and in every release tarball and is
checked against the real dependency set by a test (`scripts/gen-third-party.sh` regenerates it; it refuses a dependency it has no licence entry for).

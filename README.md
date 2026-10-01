# ClipShare

[![Go Version](https://img.shields.io/badge/Go-1.25-00ADD8?style=flat&logo=go)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

**ClipShare** is a peer-to-peer clipboard synchronization daemon for local networks (LAN). It discovers peers via UDP broadcast and sends clipboard payloads over TCP, encrypted with a pre-shared password (see the security notice below).

---

## Features

- **Shared-password encryption**: clipboard payloads are encrypted with **AES-256-GCM** using a key derived from a pre-shared password, so plaintext does not cross the network. See the security notice below for what this does and does not protect.
- **Zero-Configuration Discovery**: Automatic peer discovery using local UDP broadcasting. Nodes dynamically enter and exit the peer registry without a centralized server.
- **Deduplication Engine**: Built-in state engine to eliminate sync loops and redundant network writes.
- **Flexible Configuration**: Defaults, an optional YAML file, and CLI flags, in that order of precedence. The password is never read from the YAML file.
- **Boundary Protections**: Bounded frame size, connection counts and peer table to limit what a hostile LAN host can consume.

---

## Security model (read before use)

ClipShare uses a **shared password**. Every device knows the same password;
there are no per-device identities. See [`docs/THREAT_MODEL.md`](docs/THREAT_MODEL.md)
for the full picture and [`SECURITY.md`](SECURITY.md) to report a vulnerability.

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
- Only plain text is synchronised, and it is written into your clipboard as-is:
  treat pasted content from any peer as untrusted.
- This version is **not wire-compatible** with earlier versions.
- Behaviour across two real machines has not yet been verified on real hardware.

**Keep the password off the command line.** `-password` is deprecated: it is
visible to other users via `ps` and stays in your shell history. Use a file:

```bash
umask 077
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
|  | (X11/Wayland/etc)|         |  (Deduplication) |         | (AES-256-GCM)|  |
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

ClipShare interacts with your system's native clipboard interface. On Linux X11 systems, ensure `xclip` is installed.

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

---

## Quick Start

Run ClipShare on two or more devices connected to the same local network using a matching pre-shared password:

```bash
./bin/clipshare -listen :9090 -password-file ~/.config/clipshare/password
```

Once launched, copy text on Device A and it is decrypted and applied to Device B's clipboard. Changes are detected by polling, so the delay is up to one `-interval` (500ms by default) plus network time. `-listen` defaults to `:9090`, so it can be omitted.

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
| `-interval` | `poll_interval` | `500ms` | How often the local clipboard is checked (50ms to 1h) |
| `-max-payload-size` | `max_payload_size` | `10481664` | Largest clipboard item, in bytes, that is sent or accepted (1 to 10481664: the wire format's 10 MiB frame limit less headroom) |
| `-log-level` | `log_level` | `info` | `debug`, `info`, `warn` or `error` |
| `-config` | n/a | see below | Path to a YAML config file |
| `-password-file` | **not allowed in YAML** | none | **A password source is required.** File holding the shared password (mode 0600, owned by you); `-` reads stdin |
| `-password` | **not allowed in YAML** | none | **Deprecated and insecure** (visible in `ps` and shell history). Use `-password-file` |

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

### Network-namespace test (needs root)

Loopback tests cannot tell two machines apart (every address is the same host).
`scripts/netns-test.sh` runs two real daemons in separate network namespaces with
distinct IPs (10.77.0.1 and 10.77.0.2) joined by a virtual switch, and checks
discovery and delivery in both directions. It needs root and never touches your
real interfaces; everything is removed on exit.

```bash
CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare   # as your own user
sudo ./scripts/netns-test.sh                               # add --negative-control to prove it can fail
sudo ./scripts/netns-test.sh cleanup                       # only after a killed run
```

This is **not** a substitute for testing on two real machines (it cannot cover
Wi-Fi isolation, routers, firewalls or NAT). For that use `scripts/lan-test.sh`.

### Fuzzing

```bash
go test ./pkg/protocol -run '^$' -fuzz FuzzReadFrame -fuzztime 60s
```
(also `FuzzParseBeacon` in `pkg/discovery`, and `FuzzDecrypt` / `FuzzRoundTrip` in `pkg/crypto`.)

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
│   └── clipshare/             # Daemon entry point (main.go)
├── docs/                       # DECISIONS.md (engineering log), THREAT_MODEL.md
├── pkg/
│   ├── clipboard/             # OS clipboard abstractions (X11 via xclip, text only)
│   ├── config/                 # defaults -> YAML -> flags configuration loader
│   ├── crypto/                 # Argon2id + HKDF, AES-256-GCM, replay protection, beacon HMAC
│   ├── discovery/              # authenticated UDP peer discovery registry and beaconing
│   ├── protocol/               # length-prefixed frame format
│   ├── secret/                 # loads the password from a protected file or stdin
│   ├── sync/                   # De-duplication and state synchronization engine
│   └── transport/              # TCP client/server with connection limits
├── scripts/                    # lan-test.sh: two-machine smoke test
├── SECURITY.md
└── test/
    └── e2e/                    # Multi-node tests and a real-daemon hostile-input test
```

---

## License

Distributed under the **MIT License**. See [`LICENSE`](LICENSE) for more information.

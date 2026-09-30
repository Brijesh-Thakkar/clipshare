# ClipShare

[![Go Version](https://img.shields.io/badge/Go-1.24-00ADD8?style=flat&logo=go)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

**ClipShare** is a peer-to-peer clipboard synchronization daemon for local networks (LAN). It discovers peers via UDP broadcast and sends clipboard payloads over TCP, encrypted with a pre-shared password (see the security notice below).

---

## Features

- **Shared-password encryption**: clipboard payloads are encrypted with **AES-256-GCM** using a key derived from a pre-shared password, so plaintext does not cross the network. See the security notice below for what this does and does not protect.
- **Zero-Configuration Discovery**: Automatic peer discovery using local UDP broadcasting. Nodes dynamically enter and exit the peer registry without a centralized server.
- **Deduplication Engine**: Built-in state engine to eliminate sync loops and redundant network writes.
- **Flexible Configuration**: Cascading configuration hierarchy supporting defaults, YAML configuration files, and CLI flags.
- **Boundary Protections**: Strict maximum payload size bounds to prevent memory exhaustion attacks.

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

Ensure you have **Go 1.24+** installed.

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

Once launched, copy text on Device A, and it will automatically decrypt and apply to Device B's clipboard within milliseconds.

---

## Configuration

ClipShare follows a 3-layer configuration hierarchy:

**Defaults → YAML File → CLI Flags**

### CLI Flags

| Flag                | Default                | Description                                          |
| ------------------- | ---------------------- | ---------------------------------------------------- |
| `-listen`           | `:9090`                | TCP server address for receiving clipboard items     |
| `-bcast`            | `255.255.255.255:9091` | UDP broadcast destination for peer discovery         |
| `-bcast-listen`     | `:9091`                | UDP port to listen on for peer discovery beacons     |
| `-interval`         | `250ms`                | Local clipboard polling interval                     |
| `-max-payload-size` | `10485760` (10MB)      | Maximum allowed clipboard item size in bytes         |
| `-log-level`        | `info`                 | Logging verbosity (`debug`, `info`, `warn`, `error`) |
| `-config`           | *None*                 | Path to optional YAML configuration file             |
| `-password-file`    | *None*                 | **Required (or `-password`).** File holding the shared password (mode 0600); `-` reads stdin |
| `-password`         | *None*                 | **Deprecated, insecure** (visible in `ps`/history). Use `-password-file` |

### YAML Configuration File

Create a YAML file such as `config.yaml`:

```yaml
listen: "0.0.0.0:9090"
bcast: "192.168.1.255:9091"
bcast_listen: ":9091"
interval: 250ms
max_payload_size: 10485760
log_level: debug
```

Run with the configuration file:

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
│       └── ci.yml             # GitHub Actions CI pipeline (file is go.yml)
├── cmd/
│   └── clipshare/             # Daemon entry point (main.go)
├── pkg/
│   ├── clipboard/             # OS clipboard abstractions
│   ├── config/                 # YAML/CLI cascading configuration loader
│   ├── crypto/                 # AES-256-GCM encryption package
│   ├── discovery/              # UDP peer discovery registry and beaconing
│   ├── sync/                   # De-duplication and state synchronization engine
│   └── transport/              # Length-prefixed TCP streaming client/server
└── test/
    └── e2e/                    # End-to-end multi-node integration test suite
```

---

## License

Distributed under the **MIT License**. See [`LICENSE`](LICENSE) for more information.

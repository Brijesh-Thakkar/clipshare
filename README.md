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

## Security notice (read before use)

> **The current key derivation is weak and is being replaced.** The key is
> `SHA-256(password)`: no salt, no stretching, and it is not Argon2id. Anyone
> who captures one encrypted message on your network can try password guesses
> offline at very high speed, so a short or guessable password can be
> recovered. Use a long random password (20+ random characters) until this is
> fixed. Earlier versions of this README incorrectly claimed Argon2id.

What the current version provides and does **not** provide:

- **Provides:** confidentiality and tamper detection of clipboard payloads
  against someone who does not know the password (AES-256-GCM).
- **Not provided:** this is a shared-secret model, not "zero trust". Anyone
  who has the password is fully trusted; there is no per-device identity or
  revocation (changing the password re-keys every device); there is no
  forward secrecy (a leaked password decrypts previously captured traffic).
- **Not provided yet:** replay protection (a captured message can currently be
  re-sent and will overwrite the clipboard), and peer discovery is
  unauthenticated UDP broadcast, so any LAN host can announce itself as a peer.
- **Password on the command line** (`-password`) is visible to other local
  users via `ps` / `/proc/<pid>/cmdline` and is saved in shell history.
- **Only use ClipShare on networks you trust** until the hardening milestone
  is complete. Cross-machine operation has not yet been verified on real
  hardware.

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
./bin/clipshare -password "your-secure-preshared-key"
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
| `-password`         | *None*                 | **Required.** Pre-shared key for network encryption  |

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
./bin/clipshare -config config.yaml -password "your-secure-preshared-key"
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
│       └── ci.yml             # GitHub Actions CI pipeline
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

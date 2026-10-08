# Changelog

All notable changes to ClipShare. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

> **About the version number.** A tag `v1.0.0` ("Initial stable release", 2026-09-30) was published before any of the work below: it is the original, unhardened code. Everything in this release is
> incompatible with it (different wire protocol, different command-line flags, different security model), so it is a new major version: **2.0.0**. The old tag is left as it is; do not use it.

## [2.0.0] - unreleased: the first hardened release (date to be set when the tag is made)

**Gate A has NOT been passed.** `scripts/lan-test.sh`, the test on two real machines, has never been run on real hardware (there has been no second machine). Everything below was verified on one machine, in network
namespaces on one kernel, with fake peers, or on loopback. See "What has only been verified on one machine".

### What ClipShare is

A peer-to-peer clipboard synchroniser for machines on one local network: **Linux under X11 (including XWayland), text and PNG images**, protected by a **shared password**, run as a **systemd user service**. It has no
window or tray icon: its log is the only way it talks to you. Out of scope for this release: native Wayland, Android, Noise_XX and NFC pairing, a tray app, an IPC control channel, macOS and Windows (see `docs/RELEASE-SCOPE.md`).

### What works

- **Sync** of text and PNG images between machines on one broadcast domain; automatic peer discovery by authenticated UDP broadcast; items up to `max-payload-size` (default about 10 MB).
- **Security:** Argon2id key derivation and AES-256-GCM with every header bit authenticated, replay protection, authenticated discovery, per-IP and global connection limits, validated images (PNG signature and dimensions, never decoded). Threat model and its explicit non-protections: `docs/THREAT_MODEL.md`.
- **Change detection by X11 events** (XFixes) with polling as a fallback; re-copying identical content is noticed; the idle cost is about 1 ms of CPU per second.
- **Only copies made after the daemon started are synced.** What the clipboard held at startup (possibly hours old, possibly a password) is noted in the log and left alone; copy it again to send it.
- **Small idle footprint:** about 10 MiB resident when idle. The 64 MiB Argon2id table needed while the key is derived at startup is returned to the system straight away, so `systemctl`'s `MemoryPeak` still reads about 70 MB while `MemoryCurrent` is a few MiB (`docs/MEASUREMENTS.md` section 7).
- **Large items are announced and fetched** ("debounced pull": an item of 256 KiB or more is announced and sent only when the receiver asks, after a short settle delay, so a burst of copies transfers once). This is not lazy transfer: nothing waits for you to paste.
- **Newest copy wins** when two machines copy at the same time (copy times are wall clocks, so clocks must agree within 60 s).
- **Acknowledgements:** the receiver tells the sender when it refused a copy (clock mismatch, size limit, ...); a copy refused three times is dropped with one warning.
- **No silent failures:** every copy that is not synced, and every peer that cannot be used, is reported in the log with the reason and what to do (README: "What ClipShare tells you").
- **systemd user service** (`Type=notify`, credential-based password, hardening directives), installer, `clipshare -version`, YAML configuration and flags, `-password-file`.
- **Tests:** unit, daemon-level end-to-end, GTK 3 applications as clipboard producers and consumers, INCR transfers, a network-namespace harness with a negative control, a real-systemd test, fuzzing (six targets, about 3.7 hours each in three rounds of 65, 125 and 32 minutes, the last on the release commit; no findings).

### BREAKING changes (relative to the original 2026-09-30 release)

- **The `-password` flag is removed.** A secret on the command line is visible to every local user (`ps`, `/proc/<pid>/cmdline`) and to the shell history. Use `-password-file <path>` (a file only you can read) or
  `-password-file -` (standard input). Passing `-password` is an error that says exactly this; the typed secret is never echoed.
- **Wire protocol version 3 is incompatible with every earlier version** (a 16-byte authenticated header, a different sealed body, version-bound keys, copy metadata inside the seal, ack messages). **All machines must be upgraded together**; a peer on another version is
  reported in the log, not silently ignored. Version 3 is frozen for this release line: an incompatible change needs a new protocol version.
- **Key derivation changed** (Argon2id and HKDF with version-bound labels, replacing the original construction): old and new builds cannot read each other's traffic even with the same password.
- **Configuration:** a YAML file must not contain a password key (the file is refused); unknown keys are errors; ports and addresses are validated at startup. New keys: `clipboard_backend`, `pull_threshold`, `pull_settle`.
- **Behaviour:** discovery and transfer refuse peers and messages that fail authentication; a copy larger than `max-payload-size` is no longer silently ignored but reported.

### Known limitations

- **Every holder of the password is fully trusted.** No per-device identity, no revocation, no forward secrecy; the Argon2id salt is a fixed constant, so a weak password is a weak system (use 20 or more random characters).
- **Everything you copy is sent to every peer, including passwords.** The "do not record" hints of password managers are not honoured.
- After a receiver restarts, a message captured in the last 60 s can be replayed once. Clock differences over 60 s stop sync (now reported in the log).
- Only plain text and PNG sync. HTML/rich text, file lists and images offered only as BMP/JPEG/TIFF are not carried (the log says so). GTK rewrites CR and CRLF to LF in the text it serves.
- Supported and tested: Ubuntu with GNOME (Wayland session, XWayland clients). Other desktops and compositors are untested. There is no native Wayland backend.
- No compression (measured and declined: `docs/MEASUREMENTS.md` section 6). Nothing is encrypted at rest; the daemon keeps the password in memory.
- Mount-namespace sandbox directives in the unit (`ProtectSystem`, `ProtectHome`, `ProtectHostname`, ...) are accepted but **silently ignored** by user managers on systems that restrict unprivileged user namespaces (Ubuntu with AppArmor, as tested); seccomp and no-new-privileges are verified to be enforced.

### What has only been verified on one machine

- **Two real machines (Gate A): not done.** Discovery by broadcast across a real router or access point, Wi-Fi client isolation, firewalls, NAT, real latency and loss, and the acknowledgement path between two real hosts are unverified.
- Network namespaces (`scripts/netns-test.sh`, scenarios 1 to 4 and the negative control) passed on the owner's machine on 2026-10-04 on real root namespaces: two network stacks and two X servers on one kernel. That run predates the acks, the silent-failure work and the retry cap.
- The systemd unit was run under the real user manager of one Ubuntu machine (GNOME), with a private X server; logout/login and reboot persistence were tested once there, with `Linger=yes` set (the service is bound to the graphical session and restarts with it). A system with `Linger=no`, and any other desktop, are untested.
- Real applications: GTK 3 (through PyGObject) and hand-written X11 clients (INCR, stalled owners, clipboard managers). **Not tested:** Qt applications, Firefox, Chromium, LibreOffice, a real clipboard-manager daemon, any Wayland-native application. Manual checklist: `docs/REAL_APPS.md`.
- Performance numbers (`docs/MEASUREMENTS.md`) are from one machine on loopback; wire throughput in the compression analysis is assumed, not measured.
- CI runs the whole suite under the race detector on GitHub's runners; the network-namespace job runs there too.

### Upgrading

Upgrade every machine at once. Replace any use of `-password` with `-password-file`. Read the log after the first start: a peer on another version, a clock mismatch, a different password or a broadcast address that does not work are each reported by name.

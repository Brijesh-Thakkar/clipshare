# Measurements

Everything here is a **measurement on one machine under stated conditions, not a guarantee or an
acceptance criterion.** Re-run the commands to reproduce on your hardware.

**Machine:** Intel Core i5-13420H (12 threads), Ubuntu on Linux 7.0, Go 1.26, `xclip` and a private
`Xvfb` (not a full desktop session), 1 run per case unless stated. Clock tick for CPU accounting: 10 ms.

## 1. What polling costs per tick (the BEFORE number)

Command: `go test ./pkg/clipboard/x11 -run '^$' -bench 'PollTick|HashOnly' -benchtime 50x -count 3`
Each "full tick" is what the engine did on every poll before change events: ask which formats are
present (spawns `xclip`), read the content (spawns `xclip` again, and for text a third time to pick a
target), hash it. Three runs agreed within about 5%; the median is shown.

| clipboard content | formats query only | full tick (query + read + hash) |
|---|---|---|
| text, 11 bytes | 1.87 ms | 5.6 ms (3.6 ms after reading UTF8_STRING directly) |
| PNG, 1 MiB (incompressible) | 1.89 ms | 7.5 ms |
| PNG, 7.5 MiB (incompressible) | 1.86 ms | 24.1 ms |
| SHA-256 alone, 1 MiB / 8 MiB | 0.48 ms / 3.8 ms (about 2.2 GB/s) | |

Reading: the hash is about 15% of an 8 MiB tick; the rest is starting `xclip` processes and moving the
bytes through a pipe. So "hashing a multi-MB image every tick" is a real cost but not the main one.

## 2. What the daemon costs while the clipboard is IDLE (the AFTER number)

Command: `./benchmarks/idle-cost.sh 20` (real daemon, real `xclip`, private Xvfb, an item on the
clipboard, no peers, 3 s warm-up then 20 s measured; CPU = daemon plus the `xclip` processes it spawned).

| detection mode | content | CPU while idle | peak memory |
|---|---|---|---|
| change events (default `auto`) | text | < 0.5 ms/s (0.0%) | 71 MiB |
| polling, 500 ms (old default) | text | 13 ms/s (1.3% of a core) | 73 MiB |
| polling, 250 ms | text | 25 ms/s (2.5%) | 76 MiB |
| change events | 7.5 MiB PNG | 1 ms/s (0.1%) | 94 MiB |
| polling, 500 ms | 7.5 MiB PNG | 47.5 ms/s (4.75%) | 131 MiB |
| polling, 250 ms | 7.5 MiB PNG | 91 ms/s (9.1%) | 132 MiB |

Reading: with an image on the clipboard, polling at the old 250-500 ms intervals kept a core 5-9% busy
doing nothing and held about 37 MiB more memory (the image is re-read and buffered every tick). With change
events the same idle daemon uses about 1 ms of CPU per second. The cost of an ACTUAL copy (read, validate,
hash, seal, send) is the same in both modes.
Memory figure of 70+ MiB is dominated by the one-time Argon2id derivation (64 MiB) at startup.

## 3. Caveats

- `Xvfb` is a minimal X server; a real desktop's server and selection-owner applications may behave differently
  (for example a browser serves `TARGETS` and large selections slower than `xclip` does).
- One 20 s run per case; the idle CPU for events is at the limit of the 10 ms accounting tick.
- No peers and no network: send cost is not included.
- The events path needs the XFixes extension; if unavailable the daemon polls (and logs it).

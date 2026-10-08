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

## 3. Large-image transfer between two daemons (M3.5)

Command: `CLIPSHARE_MEASURE=1 CLIPSHARE_MEASURE_OUT=/tmp/m.txt go test ./test/e2e -run MeasureLargeImage -v -timeout 30m`
(date 2026-10-04, same machine as above, powersave governor, otherwise idle). Two REAL daemons on loopback, each on its
own private Xvfb with the real `xclip`. Latency = from the moment A's `xclip -i` returns (A owns the image) until B's
clipboard offers byte-identical PNG, polled every ~3 ms from outside (so each number includes up to ~5 ms of the
measuring `xclip -o`). Images are incompressible RGBA noise (the worst case; real screenshots are smaller). No real network.

| mode | image | PNG bytes | median | min..max | n |
|---|---|---|---|---|---|
| inline (`-pull-threshold 0`) | ~100 KiB | 102,999 | 9 ms | 8..14 ms | 12 |
| inline | ~1 MiB | 1,045,650 | 22 ms | 20..23 ms | 12 |
| inline | ~3 MiB | 3,155,085 | 42 ms | 35..51 ms | 12 |
| inline | ~8 MiB | 8,075,925 | 89 ms | 70..97 ms | 12 |
| announce/fetch, `-pull-settle 100ms` | ~100 KiB | 102,999 | 112 ms | 109..114 ms | 12 |
| announce/fetch, 100 ms | ~1 MiB | 1,045,650 | 125 ms | 119..128 ms | 12 |
| announce/fetch, 100 ms | ~3 MiB | 3,155,085 | 150 ms | 145..158 ms | 12 |
| announce/fetch, 100 ms | ~8 MiB | 8,075,925 | 195 ms | 186..201 ms | 12 |
| announce/fetch, default `-pull-settle 2s` | ~100 KiB | 102,999 | 2.011 s | 2.010..2.011 s | 4 |
| announce/fetch, 2 s | ~1 MiB | 1,045,650 | 2.025 s | 2.018..2.027 s | 4 |
| announce/fetch, 2 s | ~3 MiB | 3,155,085 | 2.050 s | 2.043..2.061 s | 4 |
| announce/fetch, 2 s | ~8 MiB | 8,075,925 | 2.097 s | 2.089..2.103 s | 4 |

The fetch itself (fetch request, reply, hash and validation, and the clipboard write on B), taken from the daemon's debug
log between `event=fetching` and `event=applied`, was 3 ms (100 KiB), 7 ms (1 MiB), 15-18 ms (3 MiB) and 36 ms (8 MiB).

Reading: on loopback the transfer cost is small and roughly linear in size (about 10 ms per MiB end to end inline). With
announce/fetch the latency is the settle delay plus the fetch, so **the default 2 s settle dominates everything**: an image
copied on A appears on B about two seconds later. That is the price of debounced pull (it is what lets a burst cost one
transfer) and is configurable down to 100 ms. On a real LAN the transfer part grows with bandwidth (an 8 MiB image on
100 Mbit/s Wi-Fi is on the order of 0.7 s of wire time by arithmetic, NOT measured here); only the loopback figures above were measured.

## 4. Event mode versus polling while images are actually being copied (M3.5)

Command: `... -run MeasureDetectionModes`. A copies a new image every 2 s for 60 s; B receives it (inline). CPU is the
daemon plus its waited-for `xclip` children, from `/proc/PID/stat`, per second of wall time (10 ms accounting tick).
It excludes the measuring harness's own `xclip` reads and the X server.

| detection mode | image | A CPU ms/s | B CPU ms/s | A / B peak RSS |
|---|---|---|---|---|
| change events (auto) | ~1 MiB PNG | 5.2 | 3.8 | 132 / 134 MiB |
| change events | ~100 KiB PNG | 2.5 | 1.7 | 91 / 83 MiB |
| polling, 250 ms | ~1 MiB PNG | 35.7 | 36.8 | 131 / 132 MiB |
| polling, 250 ms | ~100 KiB PNG | 20.2 | 21.3 | 123 / 123 MiB |
| polling, 500 ms | ~1 MiB PNG | 18.0 | 19.7 | 132 / 133 MiB |
| polling, 500 ms | ~100 KiB PNG | 9.8 | 10.8 | 113 / 114 MiB |

Reading: under a steady one-copy-per-2 s workload events used roughly 4-7x less CPU than polling at 250 ms and 3-4x less than
500 ms, on both the copying and the receiving side, consistent with the idle figures in section 2. Peak memory is similar
for 1 MiB images (dominated by the one-time 64 MiB key derivation plus buffers) but much lower with events for small images.
Absolute numbers are a few ms of CPU per second either way: this is about battery and wake-ups on a laptop, not about speed.

## 5. Caveats

- `Xvfb` is a minimal X server; a real desktop's server and selection-owner applications may behave differently
  (for example a browser serves `TARGETS` and large selections slower than `xclip` does).
- One 20 s run per case; the idle CPU for events is at the limit of the 10 ms accounting tick.
- Sections 1-2 had no peers and no network; sections 3-4 add a second daemon but only on loopback: real LAN bandwidth, Wi-Fi
  latency and packet loss are not included.
- Sections 3-4 use incompressible noise images and `xclip` as the producer; a browser or toolkit application serves large
  images differently (INCR chunking, slower owners) and was not part of these timings.
- The events path needs the XFixes extension; if unavailable the daemon polls (and logs it).

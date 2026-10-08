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

## 6. Would compression pay? (M4 measurement, 2026-10-08)

**This is a measurement, not an implementation.** Nothing in the daemon compresses. Question: for realistic clipboard payloads, does the wire time saved
exceed the CPU time spent compressing and decompressing?

**Method.** `benchmarks/compress/prepare.sh DIR` builds the payloads from files on a normal Linux desktop (licences and copyright notices for prose, the Go standard library
for source code, installed HTML and JSON documentation, real photographs converted to PNG, a system wallpaper for flat-colour art, and two GTK windows rendered on a private
Xvfb as UI screenshots, including a 2560x1440 code editor). `go run ./benchmarks/compress DIR` measures `compress/flate` (the standard library: no new dependency) at levels 1, 6 and 9;
`benchmarks/compress/zstd.sh DIR` measures zstd 1.5.7 with its own in-process benchmark mode for levels 1, 3 and 9 (zstd is NOT a dependency and would need one; it is here to show what a
better algorithm could do). Times are medians of at least 7 runs (at least 300 ms), on the machine of section 3 (i5-13420H, powersave governor), single thread. Full tables, every payload and
every level: `docs/measurements/compression-2026-10-08-flate.md` and `-zstd.md`.

**Net gain** = (bytes saved / link throughput) - (compress + decompress CPU time), sequential (no overlap of compressing with sending, which is how the daemon would work: it seals one message).
Positive means compressing makes the transfer finish sooner. The link speeds are ASSUMPTIONS about networks (100, 300 and 1000 Mbit/s of payload throughput), not measurements: only the loopback
figure of section 3 (about 10 ms per MiB end to end) was measured, and it includes the xclip read and write, so it is a bound on the non-wire cost, not a wire speed.

| payload | bytes | flate-1: ratio, compress+decompress CPU | flate-1 net gain at 100 Mbit/s / 300 Mbit/s / 1 Gbit/s | zstd-3: ratio, CPU | zstd-3 net gain at 100 Mbit/s / 300 Mbit/s / 1 Gbit/s |
|---|---|---|---|---|---|
| text-1KiB.txt | 1024 | 0.515, 0.12 ms | -0.1 ms / -0.1 ms / -0.1 ms | 0.536, 0.01 ms | +0.0 ms / +0.0 ms / -0.0 ms |
| text-64KiB.txt | 65536 | 0.307, 0.82 ms | +2.8 ms / +0.4 ms / -0.5 ms | 0.262, 0.22 ms | +3.6 ms / +1.1 ms / +0.2 ms |
| text-1MiB.txt | 1048576 | 0.242, 9.40 ms | +54.2 ms / +11.8 ms / -3.0 ms | 0.142, 2.51 ms | +69.4 ms / +21.5 ms / +4.7 ms |
| code-8KiB.go | 8192 | 0.407, 0.21 ms | +0.2 ms / -0.1 ms / -0.2 ms | 0.388, 0.04 ms | +0.4 ms / +0.1 ms / -0.0 ms |
| code-64KiB.go | 65536 | 0.350, 0.96 ms | +2.4 ms / +0.2 ms / -0.6 ms | 0.306, 0.27 ms | +3.4 ms / +0.9 ms / +0.1 ms |
| code-1MiB.go | 1048576 | 0.320, 11.80 ms | +45.3 ms / +7.2 ms / -6.1 ms | 0.257, 4.29 ms | +58.1 ms / +16.5 ms / +2.0 ms |
| html-64KiB.html | 65536 | 0.320, 0.87 ms | +2.7 ms / +0.3 ms / -0.5 ms | 0.282, 0.23 ms | +3.5 ms / +1.0 ms / +0.1 ms |
| html-1MiB.html | 1048576 | 0.116, 4.70 ms | +69.4 ms / +20.0 ms / +2.7 ms | 0.034, 0.87 ms | +80.2 ms / +26.1 ms / +7.2 ms |
| json-64KiB.json | 65536 | 0.142, 0.47 ms | +4.0 ms / +1.0 ms / -0.0 ms | 0.132, 0.09 ms | +4.5 ms / +1.4 ms / +0.4 ms |
| json-1MiB.json | 1048576 | 0.125, 5.40 ms | +68.1 ms / +19.1 ms / +2.0 ms | 0.114, 2.05 ms | +72.3 ms / +22.8 ms / +5.4 ms |
| ui-screenshot.png | 93638 | 0.816, 1.03 ms | +0.3 ms / -0.6 ms / -0.9 ms | 0.700, 0.19 ms | +2.1 ms / +0.6 ms / +0.0 ms |
| ui-screenshot-optimised.png | 101518 | 0.782, 1.07 ms | +0.7 ms / -0.5 ms / -0.9 ms | 0.611, 0.20 ms | +3.0 ms / +0.9 ms / +0.1 ms |
| ui-screenshot-fastpng.png | 108262 | 0.503, 1.05 ms | +3.3 ms / +0.4 ms / -0.6 ms | 0.450, 0.18 ms | +4.6 ms / +1.4 ms / +0.3 ms |
| ui-editor-2560x1440.png | 143989 | 0.854, 2.07 ms | -0.4 ms / -1.5 ms / -1.9 ms | 0.800, 0.62 ms | +1.7 ms / +0.1 ms / -0.4 ms |
| flat-art-1920x1080.png | 423036 | 1.000, 0.94 ms | -0.9 ms / -0.9 ms / -0.9 ms | 1.000, 0.28 ms | -0.3 ms / -0.3 ms / -0.3 ms |
| photo-800x500.png | 699869 | 1.000, 1.63 ms | -1.6 ms / -1.6 ms / -1.6 ms | 1.000, 1.02 ms | -1.0 ms / -1.0 ms / -1.0 ms |
| photo-1600x1000.png | 1178841 | 1.000, 2.27 ms | -2.3 ms / -2.3 ms / -2.3 ms | 1.000, 0.31 ms | -0.3 ms / -0.3 ms / -0.3 ms |

**Reading the numbers**

1. *Text, source code, HTML, JSON compress well, as expected:* ratios 0.03 to 0.32 at 1 MiB (HTML 0.03 to 0.12 because the sample is repetitive boilerplate; JSON 0.11 to 0.13; source code 0.26 to 0.32;
   licence prose 0.14 to 0.24 - the prose sample is full of repeated licence text, so it flatters the ratio: `xz -9` reaches 0.11 on it, and ordinary prose will compress less (not measured)).
2. *But the absolute time saved is small and only exists on slow links.* A full 1 MiB of text, code, HTML or JSON saves 45-80 ms at 100 Mbit/s, 7-26 ms at 300 Mbit/s, and between -6 and +7 ms at 1 Gbit/s depending on the algorithm. With the standard library's
   flate (the only option without a new dependency) compressing 1 MiB at level 1 costs 5-12 ms of CPU and **loses** at 1 Gbit/s on text and code (-3 and -6 ms), gaining only 2-3 ms on HTML and JSON. zstd-3 is 3-5x cheaper in CPU and still gains only 2-7 ms at 1 Gbit/s.
3. *Small payloads gain nothing worth having.* 1 KiB: net 0 at any speed. 8 KiB: at most 0.4 ms at 100 Mbit/s. 64 KiB: 2.4-4.5 ms at 100 Mbit/s, 0.2-1.4 ms at 300 Mbit/s. Typical clipboard text is far below 64 KiB (not measured here).
4. *Photographic PNG: no gain at all (ratio 1.000), and compressing it is a pure loss* of 0.3-2.3 ms. Flat-colour vector artwork saved as PNG: also 1.000. This agrees with the expectation.
5. **The expectation is only partly right for PNG: UI screenshots DO compress.** Screenshots of flat user interfaces rendered by GTK compressed to 0.45-0.80 of their size with zstd-3 (0.50-0.85 with flate-1): deflate's 32 KiB window
   and the encoder's settings leave redundancy that a larger-window compressor finds (`xz -9` gets 0.43-0.73 of the file). A PNG written with the fastest zlib level (some applications do this) compresses the most (0.45 with zstd). But these screenshots are
   small (94-144 KB), so the absolute gain is 1.7-4.6 ms at 100 Mbit/s and 0.1-1.4 ms at 300 Mbit/s: invisible. A 4K flat-UI screenshot would be larger, but we did not measure one, and a real desktop with anti-aliasing,
   shadows and photographs in it will compress less than these synthetic windows.
6. *Where the user-visible time actually goes:* an image above 256 KiB waits the default 2 s settle delay before it is fetched (section 3), and fetch+apply is 3-36 ms. Compression could change the fetch part by milliseconds; it cannot touch the 2 s.
7. *The break-even link speed* (bytes saved per CPU-second, for the 1 MiB text, code, HTML and JSON samples) is 0.5-1.6 Gbit/s for flate-1 and 1.4-9 Gbit/s for zstd-3: compression wins on any link slower than that, which is every
   Wi-Fi link, but "wins" means tens of milliseconds on the largest ordinary payloads.

**Limits of this measurement.** Wire throughput is assumed, not measured; no real LAN or Wi-Fi was used. Payloads come from this machine (prose is unrepresentatively repetitive; the screenshots are synthetic Xvfb
renderings, not a real desktop; the photographs are two images). Single-threaded, one machine, sequential model (overlapping compression with sending would help slightly). The distribution of real clipboard
sizes was not measured; if most copies are a few hundred bytes (likely), compression is irrelevant to nearly all of them. Compressed sizes include no protocol overhead.

**Recommendation: not worth building for v2.0.0** (details and reasoning in `DECISIONS.md`, "M4 measurement"). It gains tens of milliseconds, only on slow links, only for the rarest large text payloads, and nothing for photographic images,
at the price of a new dependency (or a 3-4x worse algorithm), a new attack surface (decompression bombs, a compress-then-encrypt side channel to analyse) and a larger test matrix.

## 7. Idle memory and the Argon2id derivation (2026-10-08)

**Outcome: fixed.** The daemon calls `debug.FreeOSMemory()` once right after the key derivation (`cmd/clipshare/main.go`); a test pins it (`TestIdleResidentMemoryIsFarBelowTheArgon2idTable`: resident memory once listening must be under 32 MiB; it was 73 and is now 8). The 50 MB design target is about *steady-state idle* memory, which is now far inside it. **`systemctl` will still show a `MemoryPeak` of about 70 MB** (measured 68-69 MiB, below): that is the high-water mark from the few milliseconds at startup when the 64 MiB Argon2id table exists, and it cannot be lower without weakening the derivation. Read `MemoryCurrent` (or `systemctl status`'s "Memory:") for what the idle daemon uses.

The cgroup figure `systemctl` reports, as a transient user service on a private Xvfb (old = the shipped build before the fix, new = with the fix; one run each, flat between 5 s and 30 s):

| build | `MemoryCurrent` | `MemoryPeak` |
|---|---|---|
| before the fix | 67 MiB | 69 MiB |
| after the fix | 3 MiB | 68 MiB |

The first-install reading that prompted this (68 MB current, 69.9 MB peak) matches the "before" row. The sections below are the investigation, with the daemon as it was then.

**Why:** on the first real systemd install `systemctl` reported 68 MB (peak 69.9 MB) for an idle daemon; the design target was under 50 MB. The suspicion: the one-time Argon2id allocation (64 MiB, `pkg/crypto`) stays with the Go runtime after startup.

**Method:** `benchmarks/idle-rss.sh BINARY PORT 2 8 20 45 75` runs a binary as a plain child process against a private Xvfb (real `xclip`, empty clipboard, no peers) and reads `/proc/PID/status`. Three builds of the same commit: **A** as shipped; **B** with the Argon2id parameters cut to t=1, m=64 KiB so the derivation allocates nothing (a *measurement* build, never to be shipped); **C** as A plus `debug.FreeOSMemory()` immediately after `NewCipher` in `main.go`. Same machine as the other sections (i5-13420H, Go 1.26). One run each; the figures were flat to the MiB across all five samples, so more runs would not have changed the picture.

| build | resident at 2 s | at 75 s | anonymous at 75 s | peak (VmHWM) |
|---|---|---|---|---|
| A: as shipped (m=64 MiB, t=3) | 73 MiB | 73 MiB | 67 MiB | 73 MiB |
| B: derivation made trivial | 8 MiB | 8 MiB | 2 MiB | 8 MiB |
| C: A + `debug.FreeOSMemory()` after the derivation | 9 MiB | 9 MiB | 3 MiB | 72 MiB |

**Reading:**
1. The suspicion is right. Nothing else in the idle daemon is large: 8 MiB without the derivation. The 64 MiB table is garbage right after the derivation, but the Go runtime keeps the pages (they stay resident for at least the 75 s sampled, with no sign of release), so the daemon carries them forever.
2. One call to `debug.FreeOSMemory()` at startup returns them: 9 MiB resident, flat. It does not weaken the derivation (same Argon2id parameters, same key) and costs one forced GC at startup.
3. **The peak is unchanged (72-73 MiB): the table must exist while the key is derived.** `systemctl`'s `MemoryPeak` is a high-water mark and will keep reading about 70 MB however the idle figure falls; only `MemoryCurrent` (and RSS) improves. If the target is on the PEAK, it cannot be met without weakening the parameters, which is ruled out.
4. Not measured here: the cgroup figure `systemctl` shows also counts page cache and the spawned `xclip` processes, so it will be somewhat above the daemon's own RSS. Memory while an image is being transferred is a separate matter (section 4, 94-132 MiB with a 7.5 MiB PNG on the clipboard).
5. Section 2's "peak memory" column (71-76 MiB for text) was this same table, not idle use.

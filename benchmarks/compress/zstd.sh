#!/usr/bin/env bash
# zstd's own in-process benchmark (no process-spawn cost) over the same payloads, in the same columns as the Go harness.
# zstd is NOT a dependency of ClipShare and would need one (a pure-Go port) if chosen; this shows what a better algorithm than
# the standard library's flate could achieve, as an indicator. Needs the zstd CLI.
#   ./benchmarks/compress/zstd.sh DIR
set -euo pipefail
dir="${1:?usage: zstd.sh DIR}"
echo "| payload | bytes | level | compressed | ratio | compress | decompress | xz -9 (redundancy indicator) | net vs 100 Mbit/s | net vs 300 Mbit/s Wi-Fi | net vs 1 Gbit/s | net vs loopback M3.5 (~100 MiB/s) |"
echo "|---|---|---|---|---|---|---|---|---|---|---|---|"
for f in "$dir"/*; do
  xz="$(xz -9 -c "$f" | wc -c)"
  for lvl in 1 3 9; do
    # zstd rewrites one progress line with \r; the last line carrying both speeds is the result for this level.
    zstd -b"$lvl" -i1 "$f" 2>&1 | tr '\r' '\n' | grep -E 'MB/s, +[0-9.]+ MB/s' | tail -1 | python3 -I -c '
import re, sys
name, xz, lvl = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
links = [100e6/8, 300e6/8, 1e9/8, 100*1024*1024]
for line in sys.stdin:
    m = re.search(r"(\d+) ->\s+(\d+) \(x([\d.]+)\),\s+([\d.]+) MB/s,\s+([\d.]+) MB/s", line)
    if not m:
        continue
    size, comp = int(m[1]), int(m[2])
    tc, td = size / (float(m[4]) * 1e6), size / (float(m[5]) * 1e6)
    fmt = lambda t: ("%.0f µs" % (t * 1e6)) if t < 1e-3 else ("%.1f ms" % (t * 1e3))
    row = "| %s | %d | zstd-%d | %d | %.3f | %s | %s | %d |" % (name, size, lvl, comp, comp / size, fmt(tc), fmt(td), xz)
    for bw in links:
        row += " %+.1f ms |" % (((size - comp) / bw - (tc + td)) * 1000)
    print(row)
' "$(basename "$f")" "$xz" "$lvl"
  done
done

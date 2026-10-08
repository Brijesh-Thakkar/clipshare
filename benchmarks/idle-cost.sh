#!/usr/bin/env bash
# Measures what the daemon costs while the clipboard is IDLE, per detection mode and content.
#
#   ./benchmarks/idle-cost.sh [seconds]        (default 20)
#
# Runs the real daemon with the real xclip against a PRIVATE Xvfb (never your real clipboard),
# with an item already on the clipboard and no peers, and reports CPU time (the daemon plus the
# xclip processes it spawned) and peak memory. These are measurements on this machine, not guarantees.
set -euo pipefail
cd "$(dirname "$0")/.."

SECS="${1:-20}"
BIN="$(pwd)/bin/clipshare"
[ -x "$BIN" ] || { CGO_ENABLED=0 go build -o "$BIN" ./cmd/clipshare; }
command -v Xvfb >/dev/null && command -v xclip >/dev/null || { echo "needs Xvfb and xclip" >&2; exit 2; }
CLK="$(getconf CLK_TCK)"

TMP="$(mktemp -d)"; chmod 700 "$TMP"
XPID=""; DPID=""
cleanup() { [ -n "$DPID" ] && kill "$DPID" 2>/dev/null; [ -n "$XPID" ] && kill -TERM "$XPID" 2>/dev/null; wait 2>/dev/null; rm -rf "$TMP"; }
trap cleanup EXIT

# A valid, incompressible ~8 MiB grayscale PNG (stored deflate blocks), built without any image library.
python3 - "$TMP/big.png" <<'PYEOF'
import os, struct, sys, zlib
w = h = 2800
raw = b"".join(b"\x00" + os.urandom(w) for _ in range(h))
def chunk(t, d):
    c = struct.pack(">I", len(d)) + t + d
    return c + struct.pack(">I", zlib.crc32(t + d) & 0xffffffff)
png = b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 0, 0, 0, 0)) \
      + chunk(b"IDAT", zlib.compress(raw, 0)) + chunk(b"IEND", b"")
open(sys.argv[1], "wb").write(png)
PYEOF
echo "test image: $(stat -c %s "$TMP/big.png") bytes"

mkfifo "$TMP/dfd"
Xvfb -displayfd 3 -nolisten tcp -screen 0 64x64x8 3>"$TMP/dfd" >/dev/null 2>&1 &
XPID=$!
read -r N < "$TMP/dfd"
export DISPLAY=":$N"
unset XAUTHORITY WAYLAND_DISPLAY

umask 077; printf 'idle-cost-benchmark-password\n' > "$TMP/pw"

run_case() { # <label> <content: text|png> <daemon flags...>
  local label="$1" content="$2"; shift 2
  if [ "$content" = png ]; then xclip -selection clipboard -t image/png -i < "$TMP/big.png"
  else printf 'a short piece of text' | xclip -selection clipboard -i; fi
  sleep 0.3

  # Real ports (the config rejects port 0). Picked per case so a lingering socket cannot collide.
  local tcp=$((30000 + RANDOM % 15000)) udp=$((45000 + RANDOM % 15000))
  "$BIN" -listen "127.0.0.1:$tcp" -bcast-listen "127.0.0.1:$udp" -bcast 127.0.0.1:9 \
         -password-file "$TMP/pw" "$@" >"$TMP/daemon.log" 2>&1 &
  DPID=$!
  sleep 3   # warm-up: Argon2id at startup, first reads
  if ! kill -0 "$DPID" 2>/dev/null; then
    echo "the daemon exited during warm-up:" >&2; cat "$TMP/daemon.log" >&2; exit 1
  fi

  local s0 s1
  s0="$(awk '{print $14+$15+$16+$17}' /proc/$DPID/stat)"
  sleep "$SECS"
  s1="$(awk '{print $14+$15+$16+$17}' /proc/$DPID/stat)"
  local hwm; hwm="$(awk '/VmHWM/ {print $2}' /proc/$DPID/status)"
  local mode; mode="$(grep -o 'mode=[a-z]*' "$TMP/daemon.log" | head -1)"

  printf '%-34s %-6s %-12s cpu=%7.1f ms/s  (%.2f%% of one core)  peak RSS=%s MiB\n' \
    "$label" "$content" "$mode" \
    "$(echo "($s1-$s0)*1000/$CLK/$SECS" | bc -l)" "$(echo "($s1-$s0)*100/$CLK/$SECS" | bc -l)" "$((hwm/1024))"

  kill "$DPID" 2>/dev/null; wait "$DPID" 2>/dev/null || true; DPID=""
}

echo "idle clipboard, ${SECS}s per case, no peers"
for content in text png; do
  run_case "events (auto)"             "$content" -clipboard-backend auto  -log-level info
  run_case "polling, 500ms (default)"  "$content" -clipboard-backend xclip -interval 500ms -log-level info
  run_case "polling, 250ms"            "$content" -clipboard-backend xclip -interval 250ms -log-level info
done

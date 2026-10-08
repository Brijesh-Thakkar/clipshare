#!/usr/bin/env bash
# Two-machine LAN test for ClipShare (GATE A): text, images, and the announce/fetch ("debounced pull") path.
#
# Run it on TWO REAL MACHINES on the same LAN, built from the SAME commit:
#
#   1. On BOTH:   ./scripts/lan-test.sh preflight      checks + build; prints what must match
#   2. On BOTH:   ./scripts/lan-test.sh run            starts the daemon, debug log to ./lan-test.log
#   3. In a second terminal on each machine, follow the matrix printed by:  ./scripts/lan-test.sh matrix
#         ./scripts/lan-test.sh set <kind> [1|2]       put a test item on THIS machine's clipboard
#         ./scripts/lan-test.sh expect <kind> [1|2]    wait for the OTHER machine's item to arrive; PASS/FAIL
#   4. On BOTH, at the end:  ./scripts/lan-test.sh report     what the daemon log says (pass criteria printed)
#
# Kinds:  text | text-large | image-small | image-large | burst
#   text         one short line          inline message
#   text-large   1 MiB of text           announced + fetched (default pull threshold is 256 KiB)
#   image-small  16x16 PNG, 136 bytes    inline message (variant 1 or 2 so each direction is distinguishable)
#   image-large  ~2 MB noise PNG         announced + fetched; real X11 INCR transfer through xclip
#   burst        four 300 KiB texts copied 300 ms apart: only the LAST must arrive, with ONE fetch
#
# This overwrites the REAL clipboard on both machines (it is a real-hardware test).
# It never prints clipboard contents and never puts the password on a command line: a throwaway 0600
# secret file lives in a private temp dir for the run and is deleted on exit. The log holds metadata
# only (sizes, peer addresses, reasons), never content.
#
# Settings (environment variables, all optional):
#   LANTEST_SECRET  shared throwaway secret; must be IDENTICAL on both machines
#                   (default: a fixed test string, fine on a trusted LAN for a short test, NOT for real use)
#   LANTEST_TCP     TCP port to listen on             (default 9090)
#   LANTEST_UDP     UDP discovery port                (default 9999)
#   LANTEST_BCAST   UDP broadcast destination ip:port (default 255.255.255.255:$LANTEST_UDP; if discovery
#                   fails, try your subnet broadcast, e.g. 192.168.1.255:9999, on BOTH machines)
#   LANTEST_PULL    -pull-threshold in bytes          (default 262144; 0 sends everything inline)
#   LANTEST_WAIT    seconds `expect` waits            (default 40)
#   LANTEST_LOG     log file written by `run`         (default ./lan-test.log)
#   BIN             daemon binary                     (default ./bin/clipshare)
set -euo pipefail

cd "$(dirname "$0")/.."

SECRET="${LANTEST_SECRET:-clipshare-lan-test-throwaway-secret}"
PORT_TCP="${LANTEST_TCP:-9090}"
PORT_UDP="${LANTEST_UDP:-9999}"
BCAST="${LANTEST_BCAST:-255.255.255.255:${PORT_UDP}}"
PULL="${LANTEST_PULL:-262144}"
WAIT="${LANTEST_WAIT:-40}"
LOG="${LANTEST_LOG:-./lan-test.log}"
BIN="${BIN:-./bin/clipshare}"
MARKER="clipshare-lan-test:"

# Two tiny valid PNGs (16x16, 136 bytes each); the receiver compares SHA-256 of what its clipboard offers.
PNG1_B64='iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAIAAACQkWg2AAAAT0lEQVR4nGLRiGLgZxAgHrEw8AswMHxgYFAgkoRoUGBguMDAIABGBNhwG4gl4TZAjJkAY8BNRRdH8wNhNt39QBjhiQfs4qPxQAwJCAAA//8vO1sVB+QK5AAAAABJRU5ErkJggg=='
PNG2_B64='iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAIAAACQkWg2AAAAT0lEQVR4nGIJ2MLAzyBAPGJh4BdgYPjAwKBAJAnRoMDAcIGBQQCMCLDhNhBLwm2AGDMBxoCbii6O5gfCbLr7gTDCEw/YxUfjgRgSEAAA//+8jluXwS+5HgAAAABJRU5ErkJggg=='

die() { echo "ERROR: $*" >&2; exit 1; }

cmd_preflight() {
  echo "== build identity (BOTH machines must print the same commit, tree clean) =="
  echo "commit: $(git rev-parse --short HEAD) on $(git rev-parse --abbrev-ref HEAD)"
  if [ -n "$(git status --porcelain)" ]; then echo "WARNING: working tree has uncommitted changes"; fi
  echo

  echo "== clock (messages more than 60s apart between machines are REJECTED) =="
  echo "UTC now: $(date -u '+%F %T')   epoch: $(date -u +%s)"
  if command -v timedatectl >/dev/null; then
    echo "NTP synchronized: $(timedatectl show -p NTPSynchronized --value 2>/dev/null || echo unknown)"
  fi
  echo "Run this on both machines at the same moment; the epochs must differ by well under 60."
  echo

  echo "== interfaces (note the IPv4 of your Wi-Fi/LAN NIC and its subnet) =="
  ip -4 -br addr | grep -v '^lo' || true
  echo

  echo "== firewall =="
  if command -v ufw >/dev/null; then
    if sudo -n true 2>/dev/null; then sudo ufw status || true; else echo "ufw installed; run 'sudo ufw status' yourself (sudo needs a password)"; fi
  else
    echo "ufw not installed (check nftables/iptables/firewalld if you use them)"
  fi
  echo "If a firewall is active allow both ports:"
  echo "  sudo ufw allow ${PORT_TCP}/tcp && sudo ufw allow ${PORT_UDP}/udp"
  echo

  echo "== xclip + display =="
  command -v xclip >/dev/null || die "xclip is not installed"
  echo "DISPLAY=${DISPLAY:-<unset>}  WAYLAND_DISPLAY=${WAYLAND_DISPLAY:-<unset>}"
  [ -n "${DISPLAY:-}" ] || die "DISPLAY is unset: xclip needs X11/XWayland"
  echo "(On Wayland, clipboard data is bridged through XWayland. This test drives xclip directly"
  echo " via 'set'/'get', which is reliable; copying in a native Wayland app may not reach xclip.)"
  echo

  echo "== tools used by the image/large tests =="
  for t in sha256sum base64 seq python3; do
    command -v "$t" >/dev/null && echo "  have $t" || echo "  MISSING $t$( [ "$t" = python3 ] && echo ' (needed only for image-large)' )"
  done
  echo

  echo "== build =="
  mkdir -p bin
  go build -o bin/clipshare ./cmd/clipshare
  ls -la bin/clipshare
  "$BIN" -h 2>&1 | grep -q -- '-password-file' || die "built binary has no -password-file flag (wrong branch?)"
  echo

  echo "== UDP broadcast reachability (optional; needs socat on both) =="
  echo "Machine A: socat -u UDP-RECV:${PORT_UDP},reuseaddr -"
  echo "Machine B: echo ping | socat - UDP-DATAGRAM:${BCAST},broadcast"
  echo "A must print 'ping'. If not: Wi-Fi client isolation, firewall, or the router drops 255.255.255.255"
  echo "(then retry with LANTEST_BCAST=<your subnet broadcast>:${PORT_UDP} on BOTH machines)."
  echo
  echo "Preflight finished. Next: ./scripts/lan-test.sh run"
}

cmd_run() {
  [ -x "$BIN" ] || die "$BIN not found; run './scripts/lan-test.sh preflight' first"

  # Private temp dir + 0600 secret file, removed on any exit path. (No exec: the shell must stay alive to
  # run the cleanup trap.)
  umask 077
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  # bash defers a trap until the foreground pipeline ends, so a SIGTERM would be ignored while the daemon runs: run the pipeline
  # in the background, wait for it, and have the trap stop its processes (a script that cannot be stopped cleanly also hangs
  # whoever started it, which is what the one-host self-check did after PASSING).
  trap 'pkill -P $$ 2>/dev/null; exit 130' INT TERM
  printf '%s\n' "$SECRET" > "$tmp/secret"
  : > "$LOG"

  echo "Starting clipshare (debug logging to $LOG). Leave this running; Ctrl+C to stop."
  echo "  listen :${PORT_TCP}   discovery :${PORT_UDP}   broadcast ${BCAST}   pull threshold ${PULL} bytes"
  echo
  echo "What you should see (the log never contains clipboard content):"
  echo "  discovery ok      the sender logs  msg=\"sent encrypted clipboard item\" ... peer=<the OTHER machine's IP>:${PORT_TCP}"
  echo "  small item        receiver logs     received message type=clip  then  decrypted clipboard item"
  echo "  large item        sender logs       sending ... (a small 'ref' message)"
  echo "                    receiver logs     received message type=ref ... debounced pull event=scheduled / fetching / applied"
  echo "                    sender logs       served a fetch"
  echo "Problems show as WARN lines:"
  echo "  rejected incoming clipboard message reason=...check clocks...   -> clocks differ by >60 s"
  echo "  reason=invalid password or corrupted message                    -> the secrets differ"
  echo "  dropped a message from an incompatible peer / peer speaks an OLDER|NEWER protocol -> different builds"
  echo "  could not fetch an announced clipboard item                     -> the announce/fetch path failed"
  echo "No 'peer=' line on the sender -> discovery failed (client isolation / firewall / broadcast dropped)."
  echo "A clock drift beyond 60 s is reported as: 'a peer on this network cannot sync with this node: clock mismatch' (WARN)."
  echo "A copy the other machine refuses is reported as 'a peer rejected our copy' (WARN) with its reason."
  echo

  "$BIN" \
    -listen ":${PORT_TCP}" \
    -bcast "${BCAST}" \
    -bcast-listen ":${PORT_UDP}" \
    -password-file "$tmp/secret" \
    -pull-threshold "${PULL}" \
    -log-level debug 2>&1 | tee -a "$LOG" &
  wait $!
}


# ---- test items --------------------------------------------------------------------------------------------

png_small() { # <1|2> -> PNG bytes on stdout
  case "${1:-1}" in 1) printf '%s' "$PNG1_B64" ;; 2) printf '%s' "$PNG2_B64" ;; *) die "variant must be 1 or 2" ;; esac | base64 -d
}

# A deterministic ~2 MB noise PNG (identical bytes on both machines: pixels come from SHA-256 in counter mode,
# stored uncompressed, so no library version can change the output).
png_large() {
  command -v python3 >/dev/null || die "python3 is required for image-large"
  python3 - "${1:-1}" <<'PY'
import hashlib, struct, sys, zlib
seed = sys.argv[1].encode()
w, h = 1000, 700
raw = bytearray()
ctr = 0
for y in range(h):
    row = bytearray()
    while len(row) < w * 3:
        row += hashlib.sha256(seed + struct.pack(">Q", ctr)).digest()
        ctr += 1
    raw += b"\x00" + row[: w * 3]
def chunk(t, d):
    c = struct.pack(">I", len(d)) + t + d
    return c + struct.pack(">I", zlib.crc32(t + d) & 0xFFFFFFFF)
# zlib stream of stored (uncompressed) blocks, so the bytes do not depend on the zlib build
z = bytearray(b"\x78\x01")
data = bytes(raw)
for i in range(0, len(data), 65535):
    blk = data[i:i + 65535]
    z += bytes([1 if i + 65535 >= len(data) else 0]) + struct.pack("<HH", len(blk), len(blk) ^ 0xFFFF) + blk
z += struct.pack(">I", zlib.adler32(data) & 0xFFFFFFFF)
sys.stdout.buffer.write(b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", w, h, 8, 2, 0, 0, 0)) + chunk(b"IDAT", bytes(z)) + chunk(b"IEND", b""))
PY
}

# (`|| true`: head closes the pipe early, seq dies of SIGPIPE, and with pipefail that would abort the script.)
text_large() { seq 1 200000 | head -c 1048576 || true; }   # deterministic 1 MiB
burst_item() { { printf 'lan-burst-%s:' "$1"; seq 1 60000 | head -c 307200 || true; } ; }

sha_of() { sha256sum | cut -d' ' -f1; }
clip_text_sha() { timeout 8 xclip -selection clipboard -t UTF8_STRING -o 2>/dev/null | sha_of; }
clip_png_sha() { timeout 8 xclip -selection clipboard -t image/png -o 2>/dev/null | sha_of; }

cmd_set() {
  command -v xclip >/dev/null || die "xclip is not installed"
  kind="${1:-text}"; v="${2:-1}"
  case "$kind" in
    text)
      token="${MARKER}$(hostname)-$(date -u +%s)"
      printf '%s' "$token" | xclip -selection clipboard -i
      echo "Set this machine's clipboard to the test token: $token" ;;
    text-large)
      text_large | xclip -selection clipboard -t UTF8_STRING -i
      echo "Set a 1 MiB text (sha256 $(text_large | sha_of))" ;;
    image-small)
      png_small "$v" | xclip -selection clipboard -t image/png -i
      echo "Set small PNG variant $v (sha256 $(png_small "$v" | sha_of))" ;;
    image-large)
      png_large "$v" | xclip -selection clipboard -t image/png -i
      echo "Set a large PNG variant $v (sha256 $(png_large "$v" | sha_of))" ;;
    burst)
      for i in 1 2 3 4; do
        burst_item "$i" | xclip -selection clipboard -t UTF8_STRING -i
        sleep 0.3
      done
      echo "Copied four 300 KiB texts 300 ms apart (the last one is 'lan-burst-4:...')" ;;
    *) die "unknown kind '$kind' (text | text-large | image-small | image-large | burst)" ;;
  esac
  echo "On the OTHER machine run:  ./scripts/lan-test.sh expect $kind${2:+ $2}   (within ${WAIT}s)"
}

# expect <kind> [variant]: wait for the item set by the other machine. Exit 0 = PASS.
cmd_expect() {
  command -v xclip >/dev/null || die "xclip is not installed"
  kind="${1:-text}"; v="${2:-1}"
  case "$kind" in
    text) check() { case "$(timeout 8 xclip -selection clipboard -o 2>/dev/null || true)" in "${MARKER}"*) return 0 ;; *) return 1 ;; esac; } ;;
    text-large) want="$(text_large | sha_of)"; check() { [ "$(clip_text_sha)" = "$want" ]; } ;;
    image-small) want="$(png_small "$v" | sha_of)"; check() { [ "$(clip_png_sha)" = "$want" ]; } ;;
    image-large) want="$(png_large "$v" | sha_of)"; check() { [ "$(clip_png_sha)" = "$want" ]; } ;;
    burst) check() { [ "$(timeout 8 xclip -selection clipboard -t UTF8_STRING -o 2>/dev/null | head -c 12 | tr -d '\0')" = "lan-burst-4:" ]; } ;;
    *) die "unknown kind '$kind'" ;;
  esac
  start=$(date +%s)
  while :; do
    if check; then echo "PASS: $kind arrived after $(( $(date +%s) - start ))s (content not shown)"; return 0; fi
    [ $(( $(date +%s) - start )) -ge "$WAIT" ] && break
    sleep 0.5
  done
  echo "FAIL: $kind did not arrive within ${WAIT}s. Check the daemon terminals on BOTH machines and run 'report'."
  return 1
}

cmd_get() { cmd_expect text; }   # the old name

cmd_matrix() {
  cat <<'EOT'
Run each row in order. "A" and "B" are your two machines; both daemons must be running ('run').
Wait for each PASS before the next row.

  #  on A                          on B                          exercises
  1  set text                      expect text                   discovery + inline text, A -> B
  2  expect text                   set text                      the same, B -> A
  3  set image-small 1             expect image-small 1          inline PNG, A -> B
  4  expect image-small 2          set image-small 2             inline PNG, B -> A
  5  set text-large                expect text-large             announce/fetch of 1 MiB text, A -> B
  6  expect image-large 2          set image-large 2             announce/fetch + INCR, B -> A (a ~2 MB image)
  7  set image-large 1             expect image-large 1          announce/fetch + INCR, A -> B
  8  set burst                     expect burst                  only the last of four large copies is fetched
  9  (both)  report                (both)  report                see the pass criteria it prints

If you have a GTK or Qt application, also copy an image from it on one machine (right-click > Copy Image in a
browser, or a screenshot tool's "copy to clipboard") and paste it into an image editor on the other.
EOT
}

cmd_report() {
  [ -s "$LOG" ] || die "no log at $LOG: start the daemon with './scripts/lan-test.sh run' on this machine first"
  n() { grep -c -- "$1" "$LOG" || true; }
  echo "== $LOG (metadata only; clipboard content is never logged) =="
  echo "sent encrypted clipboard item (inline sends, incl. refs):  $(n 'sent encrypted clipboard item')"
  echo "received message type=clip:                                $(n 'type=clip')"
  echo "received message type=ref   (announcements received):     $(n 'type=ref')"
  echo "served a fetch              (this machine served a peer): $(n 'served a fetch')"
  echo "debounced pull event=applied (fetched and applied here):  $(n 'event=applied')"
  echo "debounced pull event=fetching:                            $(n 'event=fetching')"
  echo "skipped an announced item (replaced/gone/older):          $(n 'skipped an announced clipboard item')"
  echo
  echo "peers this machine sent to (must be the OTHER machine, never this one or 127.0.0.1):"
  grep -o 'peer=[0-9a-fA-F:.\[\]]*:[0-9]*' "$LOG" | sort | uniq -c || true
  echo
  warns="$(grep -c 'level=WARN\|level=ERROR' "$LOG" || true)"
  echo "WARN/ERROR lines: $warns"
  grep 'level=WARN\|level=ERROR' "$LOG" | cut -c1-240 | head -10 || true
  echo
  cat <<'EOT'
PASS criteria for GATE A, per machine, after the whole matrix:
  - every 'expect' printed PASS on both machines;
  - 'peers this machine sent to' lists only the other machine's address;
  - 'served a fetch': machine A (it sent rows 5, 7 and 8) >= 3, machine B (it sent row 6) >= 1;
    'event=applied': machine B (rows 5, 7, 8) >= 3, machine A (row 6) >= 1;
  - the burst (row 8) cost machine A exactly ONE served fetch: compare its 'served a fetch' count before
    and after the row (the receiver applies one item, not four);
  - WARN/ERROR lines: none, except what you caused on purpose.
Any 'rejected incoming clipboard message' line is a FAIL; its reason says why.
EOT
}

case "${1:-}" in
  preflight) cmd_preflight ;;
  run) cmd_run ;;
  set) shift; cmd_set "$@" ;;
  expect) shift; cmd_expect "$@" ;;
  get) cmd_get ;;
  matrix) cmd_matrix ;;
  report) cmd_report ;;
  *) echo "usage: $0 {preflight|run|set <kind> [1|2]|expect <kind> [1|2]|matrix|report}   (see header for details)"; exit 2 ;;
esac

#!/usr/bin/env bash
# Two-machine LAN smoke test for ClipShare (GATE A).
#
#   On BOTH machines (same git commit!):
#     ./scripts/lan-test.sh preflight     # checks + build, prints what to compare
#     ./scripts/lan-test.sh run           # starts the daemon (debug logging)
#   Then, in a second terminal on each machine:
#     ./scripts/lan-test.sh set           # put a unique test token on THIS clipboard
#     ./scripts/lan-test.sh get           # show whether the OTHER machine's token arrived
#
# What it does NOT do: it never prints your clipboard contents (`get` only
# reports whether the clipboard starts with the test marker), and it never
# puts the password on the command line: a throwaway 0600 secret file is
# created in a private temp dir for the run and deleted on exit.
#
# Settings (environment variables, all optional):
#   LANTEST_SECRET  shared throwaway secret; must be IDENTICAL on both machines
#                   (default: a fixed test string, fine on a trusted LAN for a
#                   short test, NOT for real use)
#   LANTEST_TCP     TCP port to listen on            (default 9090)
#   LANTEST_UDP     UDP discovery port               (default 9999)
#   LANTEST_BCAST   UDP broadcast destination ip:port (default 255.255.255.255:$LANTEST_UDP;
#                   if discovery fails, try your subnet broadcast, e.g. 192.168.1.255:9999)
#   BIN             daemon binary                    (default ./bin/clipshare)
set -euo pipefail

cd "$(dirname "$0")/.."

SECRET="${LANTEST_SECRET:-clipshare-lan-test-throwaway-secret}"
PORT_TCP="${LANTEST_TCP:-9090}"
PORT_UDP="${LANTEST_UDP:-9999}"
BCAST="${LANTEST_BCAST:-255.255.255.255:${PORT_UDP}}"
BIN="${BIN:-./bin/clipshare}"
MARKER="clipshare-lan-test:"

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

  # Private temp dir + 0600 secret file, removed on any exit path. (No exec:
  # the shell must stay alive to run the cleanup trap.)
  umask 077
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 130' INT TERM
  printf '%s\n' "$SECRET" > "$tmp/secret"

  echo "Starting clipshare (debug logging). Leave this running; Ctrl+C to stop."
  echo "  listen :${PORT_TCP}   discovery :${PORT_UDP}   broadcast ${BCAST}"
  echo
  echo "Expected, when peers find each other and you run 'set' on one machine:"
  echo "  sender:   msg=\"sending encrypted clipboard item\" ... peers=1"
  echo "  receiver: msg=\"received encrypted clipboard item\" then msg=\"decrypted clipboard item\""
  echo "Problems show as WARN lines, e.g. msg=\"rejected incoming clipboard message\" reason=..."
  echo "  reason mentions 'check clocks'  -> clocks differ by >60s"
  echo "  reason 'invalid password'       -> secrets differ between the machines"
  echo "  'unsupported message version'   -> the machines run different builds"
  echo "No 'peers=1' on the sender            -> discovery failed (isolation/firewall/broadcast)."
  echo

  "$BIN" \
    -listen ":${PORT_TCP}" \
    -bcast "${BCAST}" \
    -bcast-listen ":${PORT_UDP}" \
    -password-file "$tmp/secret" \
    -interval 250ms \
    -log-level debug
}

cmd_set() {
  command -v xclip >/dev/null || die "xclip is not installed"
  token="${MARKER}$(hostname)-$(date -u +%s)"
  printf '%s' "$token" | xclip -selection clipboard -i
  echo "Set this machine's clipboard to: $token"
  echo "On the OTHER machine run: ./scripts/lan-test.sh get   (within a few seconds)"
  echo "(This overwrote your real clipboard on this machine and, if sync works, on the peer.)"
}

cmd_get() {
  command -v xclip >/dev/null || die "xclip is not installed"
  current="$(xclip -selection clipboard -o 2>/dev/null || true)"
  case "$current" in
    "${MARKER}"*) echo "PASS: clipboard holds a test token: $current" ;;
    *) echo "No test token on this clipboard yet. (Content not shown.)"; exit 1 ;;
  esac
}

case "${1:-}" in
  preflight) cmd_preflight ;;
  run) cmd_run ;;
  set) cmd_set ;;
  get) cmd_get ;;
  *) echo "usage: $0 {preflight|run|set|get}   (see header for details)"; exit 2 ;;
esac

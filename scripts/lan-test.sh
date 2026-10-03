#!/usr/bin/env bash
# Two-machine LAN smoke test for ClipShare (GATE A).
#
#   Run on BOTH machines:   ./scripts/lan-test.sh preflight
#   Then on BOTH machines:  ./scripts/lan-test.sh run
#
# This script never prints clipboard contents. The test password below is a
# throwaway for this test only; use a real one for real use.
set -euo pipefail

PASS="lan-test-throwaway-$(date +%Y%m%d)"
PORT_TCP=9090
PORT_UDP=9999
BIN="${BIN:-./bin/clipshare}"

cmd_preflight() {
  echo "== interfaces (note the IPv4 of your Wi-Fi/LAN NIC) =="
  ip -4 -br addr | grep -v '^lo'
  echo
  echo "== firewall =="
  if command -v ufw >/dev/null; then sudo ufw status || true; else echo "ufw not installed"; fi
  echo "(If active, you must allow: sudo ufw allow ${PORT_TCP}/tcp && sudo ufw allow ${PORT_UDP}/udp)"
  echo
  echo "== xclip + display =="
  command -v xclip && echo "DISPLAY=${DISPLAY:-<unset>}"
  echo
  echo "== build =="
  mkdir -p bin && go build -o bin/clipshare ./cmd/clipshare && ls -la bin/clipshare
  echo
  echo "== UDP broadcast reachability (optional, needs socat on both) =="
  echo "Machine A: socat -u UDP-RECV:${PORT_UDP},reuseaddr -"
  echo "Machine B: echo ping | socat - UDP-DATAGRAM:255.255.255.255:${PORT_UDP},broadcast"
  echo "A must print 'ping'. If not: Wi-Fi client isolation or firewall."
}

cmd_run() {
  echo "Starting clipshare. Leave this running; Ctrl+C to stop."
  # NOTE: -password on the CLI is the known-insecure v1 interface (M1 item 1
  # replaces it). Acceptable for a short test on a trusted machine.
  exec "$BIN" -listen ":${PORT_TCP}" -bcast "255.255.255.255:${PORT_UDP}" \
       -bcast-listen ":${PORT_UDP}" -password "$PASS" -interval 250ms
}

case "${1:-}" in
  preflight) cmd_preflight ;;
  run) cmd_run ;;
  *) echo "usage: $0 {preflight|run}"; exit 2 ;;
esac

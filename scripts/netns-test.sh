#!/usr/bin/env bash
# Network-namespace integration test: two real ClipShare daemons with separate
# network stacks and distinct IP addresses, joined by a virtual switch.
#
#   sudo ./scripts/netns-test.sh              # run the scenarios
#   sudo ./scripts/netns-test.sh --negative-control
#                                             # also build the PRE-FIX discovery code (commit before
#                                             # d19e27f) and prove this harness fails on it, i.e. that
#                                             # the test can actually fail. Set OLD_BIN=/path to use a
#                                             # prebuilt pre-fix binary instead of building from git.
#   sudo ./scripts/netns-test.sh cleanup      # remove leftovers from a killed run
#
# REQUIRES ROOT (network namespaces need CAP_SYS_ADMIN/CAP_NET_ADMIN). It never
# touches the host's own interfaces: everything lives in three namespaces
# (two nodes and a "switch") that are deleted on exit, success or failure.
#
#   [ns A 10.77.0.1/24 ]--veth--[ ns SW: bridge br0 ]--veth--[ ns B 10.77.0.2/24 ]
#
# WHAT THIS PROVES: real IP addressing, UDP broadcast crossing real (virtual)
# interfaces and a bridge, the beacon source-IP discovery fix (on loopback every
# address is the same host, which hid the original ":9090 dials itself" bug),
# TCP transfer between distinct addresses in both directions, and a 1 MiB item.
# WHAT IT DOES NOT PROVE: Wi-Fi client isolation, real router/AP broadcast
# handling, consumer firewalls, NAT, MTU/packet loss, or cross-OS interop.
# It is NOT a substitute for scripts/lan-test.sh on two real machines (GATE A).
set -euo pipefail

cd "$(dirname "$0")/.."

PREFIX="clipshare-test"
RUN_ID="$$"
NS_A="${PREFIX}-a-${RUN_ID}"
NS_B="${PREFIX}-b-${RUN_ID}"
NS_SW="${PREFIX}-sw-${RUN_ID}"
IP_A="10.77.0.1"
IP_B="10.77.0.2"
SUBNET_BCAST="10.77.0.255"
TCP_PORT=9090
UDP_PORT=9999
BIN="${BIN:-./bin/clipshare}"
PASSWORD="netns-test-throwaway-secret"
DISCOVERY_TRIES="${DISCOVERY_TRIES:-25}"   # ~1 s each; discovery needs up to ~2 beacon intervals (3 s each)

TMP=""
PIDS=()
FAILURES=0

log()  { printf '%s\n' "$*"; }
pass() { printf '  PASS  %s\n' "$*"; }
fail() { printf '  FAIL  %s\n' "$*"; FAILURES=$((FAILURES + 1)); }

need_root() {
  if [ "$(id -u)" -ne 0 ]; then
    cat >&2 <<EOF
This test needs root (network namespaces). Run:

    sudo ./scripts/netns-test.sh

(Build first as your normal user so the Go cache is not root-owned:
    CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare )
EOF
    exit 2
  fi
  command -v ip >/dev/null || { echo "'ip' (iproute2) is required" >&2; exit 2; }
}

# ---------------------------------------------------------------- teardown --

kill_pids() {
  local p
  for p in "${PIDS[@]:-}"; do
    [ -n "$p" ] && kill "$p" 2>/dev/null || true
  done
  for p in "${PIDS[@]:-}"; do
    [ -n "$p" ] && wait "$p" 2>/dev/null || true
  done
  PIDS=()
}

delete_ns() {
  local ns="$1" pid
  ip netns list 2>/dev/null | awk '{print $1}' | grep -qx "$ns" || return 0
  # Kill anything still running inside the namespace, then delete it. Deleting
  # a namespace also destroys its veth/bridge devices.
  for pid in $(ip netns pids "$ns" 2>/dev/null); do kill -9 "$pid" 2>/dev/null || true; done
  ip netns del "$ns" 2>/dev/null || true
}

teardown() {
  set +e
  kill_pids
  delete_ns "$NS_A"; delete_ns "$NS_B"; delete_ns "$NS_SW"
  [ -n "$TMP" ] && rm -rf "$TMP"
  # Verify nothing of ours is left.
  if ip netns list 2>/dev/null | grep -q "^${PREFIX}-.*-${RUN_ID}\b"; then
    echo "WARNING: namespaces from this run are still present: run '$0 cleanup'" >&2
  fi
}

cmd_cleanup() {
  need_root
  local ns n=0
  for ns in $(ip netns list 2>/dev/null | awk '{print $1}' | grep "^${PREFIX}-" || true); do
    delete_ns "$ns"; n=$((n + 1))
  done
  echo "removed $n leftover namespace(s)"
}

# ---------------------------------------------------------------- topology --

build_topology() {
  ip netns add "$NS_SW"; ip netns add "$NS_A"; ip netns add "$NS_B"

  # veth pairs are created INSIDE the switch namespace with the far end placed
  # directly into the node namespace, so no device ever exists in the host's
  # network namespace.
  ip -n "$NS_SW" link add ethA type veth peer name eth0 netns "$NS_A"
  ip -n "$NS_SW" link add ethB type veth peer name eth0 netns "$NS_B"

  ip -n "$NS_SW" link add br0 type bridge
  ip -n "$NS_SW" link set ethA master br0
  ip -n "$NS_SW" link set ethB master br0
  ip -n "$NS_SW" link set ethA up; ip -n "$NS_SW" link set ethB up; ip -n "$NS_SW" link set br0 up

  local ns ip_
  for ns in "$NS_A:$IP_A" "$NS_B:$IP_B"; do
    ip_="${ns#*:}"; ns="${ns%%:*}"
    ip -n "$ns" addr add "${ip_}/24" brd "$SUBNET_BCAST" dev eth0
    ip -n "$ns" link set eth0 up
    ip -n "$ns" link set lo up
    # A default route, as on any real LAN: without one the kernel refuses to
    # send to the limited broadcast address 255.255.255.255. The gateway
    # itself does not need to exist for broadcast.
    ip -n "$ns" route add default via 10.77.0.254 dev eth0 onlink
  done

  # Sanity: the two nodes really are different hosts.
  ip netns exec "$NS_A" ping -c1 -W2 "$IP_B" >/dev/null 2>&1 \
    || { echo "topology check failed: $IP_A cannot ping $IP_B" >&2; exit 3; }
}

# ----------------------------------------------------------------- daemons --

make_fake_xclip() {
  # xclip stand-in backed by $FAKE_CLIP_FILE; no X server is needed.
  mkdir -p "$TMP/fakebin"
  cat > "$TMP/fakebin/xclip" <<'EOF'
#!/bin/sh
case "$*" in
  *TARGETS*) [ -s "$FAKE_CLIP_FILE" ] || exit 1; echo UTF8_STRING ;;
  *" -o"*) [ -s "$FAKE_CLIP_FILE" ] || exit 1; cat "$FAKE_CLIP_FILE" ;;
  *" -i"*) cat > "$FAKE_CLIP_FILE.tmp" && mv "$FAKE_CLIP_FILE.tmp" "$FAKE_CLIP_FILE" ;;
esac
EOF
  chmod +x "$TMP/fakebin/xclip"
}

# start_daemon <ns> <name> <bcast-dest> <binary> <style: new|old>
start_daemon() {
  local ns="$1" name="$2" bcast="$3" bin="$4" style="$5"
  : > "$TMP/clip-$name"
  if [ "$style" = new ]; then
    ip netns exec "$ns" env "PATH=$TMP/fakebin:$PATH" "DISPLAY=:fake" "FAKE_CLIP_FILE=$TMP/clip-$name" \
      "$bin" -listen ":${TCP_PORT}" -bcast "$bcast" -bcast-listen ":${UDP_PORT}" \
      -password-file "$TMP/secret" -interval 200ms -log-level debug \
      > "$TMP/$name.log" 2>&1 &
  else
    # Pre-fix daemon: original flag set, password on the command line.
    ip netns exec "$ns" env "PATH=$TMP/fakebin:$PATH" "DISPLAY=:fake" "FAKE_CLIP_FILE=$TMP/clip-$name" \
      "$bin" -listen ":${TCP_PORT}" -bcast "$bcast" -bcast-listen ":${UDP_PORT}" \
      -password "$PASSWORD" -interval 200ms \
      > "$TMP/$name.log" 2>&1 &
  fi
  PIDS+=("$!")
}

stop_daemons() { kill_pids; }

wait_listening() {
  local name="$1" i
  for i in $(seq 1 50); do
    grep -q "listening on" "$TMP/$name.log" 2>/dev/null && return 0
    sleep 0.2
  done
  echo "daemon $name did not start; log:" >&2; cat "$TMP/$name.log" >&2
  return 1
}

# set_clip <name> <content>  (atomic replace so the watcher never reads a partial file)
set_clip() { printf '%s' "$2" > "$TMP/clip-$1.new" && mv "$TMP/clip-$1.new" "$TMP/clip-$1"; }
get_clip() { cat "$TMP/clip-$1" 2>/dev/null || true; }

# transfer <from> <to> <label> : keep writing fresh tokens on <from> until one
# shows up on <to>. (A copy made before any peer is discovered is HELD by the daemon for up
# to 30 s and sent when a peer appears, so the first token may arrive late; a new distinct
# value each second keeps the loop independent of that timing.)
# Returns 0 on success and sets TRANSFER_TRIES.
transfer() {
  local from="$1" to="$2" label="$3" i tok
  for i in $(seq 1 "$DISCOVERY_TRIES"); do
    tok="tok-${label}-${i}"
    set_clip "$from" "$tok"
    sleep 1
    case "$(get_clip "$to")" in "tok-${label}-"*) TRANSFER_TRIES=$i; return 0 ;; esac
  done
  return 1
}

# --------------------------------------------------------------- scenarios --

scenario_new() {
  local title="$1" bcast="$2"
  log
  log "== ${title} (broadcast to ${bcast}) =="
  : > "$TMP/A.log"; : > "$TMP/B.log"

  start_daemon "$NS_A" A "$bcast" "$BIN" new
  start_daemon "$NS_B" B "$bcast" "$BIN" new
  wait_listening A; wait_listening B

  if transfer A B A2B; then pass "A -> B delivered (after ${TRANSFER_TRIES} attempt(s), i.e. discovery worked)"; else fail "A -> B never delivered"; fi
  if transfer B A B2A; then pass "B -> A delivered (after ${TRANSFER_TRIES} attempt(s))"; else fail "B -> A never delivered"; fi

  # The source-IP fix: the peer each node dials must be the OTHER node's real
  # address. Before the fix a node advertised ":9090" and the receiver dialed itself.
  if grep -q "peer=${IP_B}:${TCP_PORT}" "$TMP/A.log"; then pass "A dialed B at ${IP_B}:${TCP_PORT}"; else fail "A never dialed ${IP_B}:${TCP_PORT}"; fi
  if grep -q "peer=${IP_A}:${TCP_PORT}" "$TMP/B.log"; then pass "B dialed A at ${IP_A}:${TCP_PORT}"; else fail "B never dialed ${IP_A}:${TCP_PORT}"; fi
  if grep -Eq "peer=(:|127\.0\.0\.1|0\.0\.0\.0)" "$TMP/A.log" "$TMP/B.log"; then fail "a node dialed itself / a wildcard address"; else pass "no node dialed itself or a wildcard address"; fi
  if grep -q 'level=WARN' "$TMP/A.log" "$TMP/B.log"; then fail "unexpected WARN lines:"; grep -h 'level=WARN' "$TMP/A.log" "$TMP/B.log" | head -5; else pass "no WARN/ERROR lines on either node"; fi

  # A 1 MiB item over real TCP between distinct addresses.
  local big sumA sumB i
  big="$(head -c 786432 /dev/urandom | base64 -w0)"   # ~1 MiB of text
  sumA="$(printf '%s' "$big" | sha256sum | cut -d' ' -f1)"
  set_clip A "$big"
  sumB=""
  for i in $(seq 1 15); do
    sleep 1
    sumB="$(get_clip B | sha256sum | cut -d' ' -f1)"
    [ "$sumB" = "$sumA" ] && break
  done
  if [ "$sumA" = "$sumB" ]; then pass "1 MiB item arrived intact (sha256 match)"; else fail "1 MiB item did not arrive intact"; fi

  stop_daemons
}

# The negative control: the same topology with the daemon built from the commit
# BEFORE the beacon source-IP fix. It must FAIL to sync; if it passes, this
# harness cannot tell the difference and its green results mean nothing.
scenario_negative_control() {
  log
  log "== negative control: pre-fix discovery must FAIL in this harness =="
  local oldbin rev src
  if [ -n "${OLD_BIN:-}" ] && [ -x "${OLD_BIN}" ]; then
    # A prebuilt pre-fix binary (e.g. built with the commands in the header of this
    # script's docs) for machines without git/go in the root environment.
    oldbin="$OLD_BIN"
    log "  using prebuilt pre-fix binary $OLD_BIN"
  else
    rev="$(git rev-parse d19e27f^ 2>/dev/null)" || { fail "commit history for d19e27f not available (set OLD_BIN)"; return; }
    src="$TMP/old-src"; mkdir -p "$src"
    git archive "$rev" | tar -x -C "$src"
    oldbin="$TMP/clipshare-old"
    if ! ( cd "$src" && CGO_ENABLED=0 GOFLAGS=-mod=mod go build -o "$oldbin" ./cmd/clipshare ) >"$TMP/oldbuild.log" 2>&1; then
      fail "could not build pre-fix commit ${rev:0:7}:"; tail -5 "$TMP/oldbuild.log"; return
    fi
    log "  built pre-fix commit ${rev:0:7}"
  fi

  : > "$TMP/A.log"; : > "$TMP/B.log"
  start_daemon "$NS_A" A "255.255.255.255:${UDP_PORT}" "$oldbin" old
  start_daemon "$NS_B" B "255.255.255.255:${UDP_PORT}" "$oldbin" old
  wait_listening A; wait_listening B

  local saved="$DISCOVERY_TRIES"; DISCOVERY_TRIES=12
  if transfer A B A2B; then
    fail "pre-fix build synced A -> B: the harness did NOT detect the :9090 bug (it is not trustworthy)"
  else
    pass "pre-fix build did not sync A -> B, as expected (harness detects the bug)"
  fi
  DISCOVERY_TRIES="$saved"
  # Be precise about WHY it failed: the pre-fix daemon must have tried to send to
  # the wildcard address it learned from the beacon (i.e. itself), not failed for
  # some unrelated reason such as a crash.
  if grep -Eq 'to :[0-9]+ in ' "$TMP/A.log" "$TMP/B.log"; then
    pass "pre-fix daemon dialed the advertised wildcard ':${TCP_PORT}' (itself): the exact original bug"
  else
    fail "pre-fix build failed, but not by dialing a wildcard address; the control proves nothing"
    tail -5 "$TMP/A.log"
  fi
  stop_daemons
}

# --------------------------------------------------------------------- main --

main() {
  case "${1:-}" in
    cleanup) cmd_cleanup; exit 0 ;;
    ""|--negative-control) ;;
    *) echo "usage: sudo $0 [--negative-control | cleanup]" >&2; exit 2 ;;
  esac
  local with_control=0; [ "${1:-}" = "--negative-control" ] && with_control=1

  need_root
  trap teardown EXIT
  trap 'exit 130' INT TERM

  TMP="$(mktemp -d)"; chmod 700 "$TMP"
  printf '%s\n' "$PASSWORD" > "$TMP/secret"; chmod 600 "$TMP/secret"

  if [ ! -x "$BIN" ]; then
    log "building $BIN (CGO-free)..."
    mkdir -p "$(dirname "$BIN")"
    if [ -n "${SUDO_USER:-}" ]; then
      sudo -u "$SUDO_USER" env "PATH=$PATH" CGO_ENABLED=0 go build -o "$BIN" ./cmd/clipshare
    else
      CGO_ENABLED=0 go build -o "$BIN" ./cmd/clipshare
    fi
  fi
  "$BIN" -h 2>&1 | grep -q -- '-password-file' || { echo "$BIN is not a current build" >&2; exit 2; }

  make_fake_xclip
  log "namespaces: $NS_A ($IP_A)  $NS_B ($IP_B)  switch $NS_SW"
  build_topology
  log "topology ok: $IP_A and $IP_B reach each other across the bridge"

  # 1. Realistic default: limited broadcast.
  scenario_new "scenario 1: default limited broadcast" "255.255.255.255:${UDP_PORT}"
  # 2. The documented fallback: subnet-directed broadcast.
  scenario_new "scenario 2: subnet-directed broadcast" "${SUBNET_BCAST}:${UDP_PORT}"
  [ "$with_control" -eq 1 ] && scenario_negative_control

  log
  if [ "$FAILURES" -eq 0 ]; then
    log "ALL PASSED. Reminder: this is NOT GATE A. It does not cover Wi-Fi isolation, real"
    log "routers/APs, firewalls, NAT or other OSes. Run scripts/lan-test.sh on two real machines"
    log "before any release tag."
    exit 0
  fi
  log "${FAILURES} CHECK(S) FAILED. Daemon logs (no clipboard content is ever logged):"
  for n in A B; do log "--- $n.log (last 15 lines)"; tail -15 "$TMP/$n.log" || true; done
  exit 1
}

main "$@"

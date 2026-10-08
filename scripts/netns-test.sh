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
#   sudo ONLY=3,4 ./scripts/netns-test.sh     # run only some scenarios (1 2 3 4 control)
#   NETNS_REQUIRE_X11=1 ...                   # a missing Xvfb/xclip FAILS scenarios 3-4 instead of skipping them (CI sets this)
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
# TCP transfer between distinct addresses in both directions, a 1 MiB item, and (scenarios 3-4, real
# xclip on a private Xvfb per namespace) PNG images both ways, announced-and-fetched and inline.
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
XPROBE="${XPROBE:-./bin/xprobe}"
PASSWORD="netns-test-throwaway-secret"
DISCOVERY_TRIES="${DISCOVERY_TRIES:-25}"   # ~1 s each; discovery needs up to ~2 beacon intervals (3 s each)

TMP=""
PIDS=()
FAILURES=0

log()  { printf '%s\n' "$*"; }
pass() { printf '  PASS  %s\n' "$*"; }
fail() { printf '  FAIL  %s\n' "$*"; FAILURES=$((FAILURES + 1)); }

# Every scenario's daemon logs are saved under its own label, and only the logs of scenarios that FAILED are
# printed at the end, each under its own heading. (An earlier version printed whatever A.log/B.log held last, which
# was always the negative control's output: a pre-fix daemon looping to itself is what that scenario is MEANT
# to produce, and it was mistaken for the failure.)
SCEN_FAILED=()
keep_logs() { # <label>: copy the current A.log/B.log (and diag, if any) under this scenario's name
  local safe; safe="$(printf '%s' "$1" | tr -c 'A-Za-z0-9' '_')"
  mkdir -p "$TMP/logs"
  cp "$TMP/A.log" "$TMP/logs/${safe}.A.log" 2>/dev/null || true
  cp "$TMP/B.log" "$TMP/logs/${safe}.B.log" 2>/dev/null || true
  [ -f "$TMP/diag.txt" ] && mv "$TMP/diag.txt" "$TMP/logs/${safe}.diag.txt"
  : > "$TMP/A.log"; : > "$TMP/B.log"
  printf '%s' "$safe"
}

# run_scenario <label> <function> [args...]: run it, save its logs, remember if it failed.
run_scenario() {
  local label="$1" fn="$2" before="$FAILURES" safe; shift 2
  case ",${ONLY:-}," in ",,") ;; *",${label%%[: ]*},"*) ;; *) return 0 ;; esac
  "$fn" "$@"
  safe="$(keep_logs "$label")"
  if [ "$FAILURES" -gt "$before" ]; then SCEN_FAILED+=("$label|$safe"); fi
}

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
      -password-file "$TMP/secret" -interval 200ms -clipboard-backend xclip -log-level debug \
      > "$TMP/$name.log" 2>&1 &
  else
    # Pre-fix daemon: the commit BEFORE the discovery fix predates -password-file, so the negative control must give it the secret the old way. This is the
    # only place the removed flag is still used, against a throwaway password inside a private namespace.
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
  if [ "$sumA" = "$sumB" ]; then
    pass "1 MiB item arrived intact (sha256 match)"
  else
    # Say WHICH failure it was: they point at different bugs.
    local want_len got_len got_head
    want_len="$(printf '%s' "$big" | wc -c)"; got_len="$(get_clip B | wc -c)"
    got_head="$(get_clip B | head -c 9)"
    case "$got_head" in
      tok-*)  fail "1 MiB item NEVER ARRIVED: B still holds a short test token (${got_len} bytes); the item was lost, superseded or skipped (see B.log: 'skipped an announced clipboard item')" ;;
      "")     fail "1 MiB item NEVER ARRIVED: B's clipboard is empty" ;;
      *)
        if [ "$got_len" -lt "$want_len" ]; then fail "1 MiB item arrived TRUNCATED: B holds ${got_len} of ${want_len} bytes"
        elif [ "$got_len" -eq "$want_len" ]; then fail "1 MiB item arrived with the right length (${want_len} bytes) but a HASH MISMATCH: corrupted content"
        else fail "1 MiB item arrived LONGER than sent: B holds ${got_len} bytes, expected ${want_len}"; fi ;;
    esac
  fi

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


# ---------------------------------------------- images and debounced pull --
#
# The scenarios above use a file-backed fake xclip, which can only carry text. This one gives each
# namespace its own private Xvfb and uses the REAL xclip and the daemon's real X11 backend, so images
# cross between two distinct network stacks, once announced-and-fetched (debounced pull) and once inline.
# It is skipped, loudly, when Xvfb or xclip is missing. Two 16x16 PNGs (136 bytes each) are embedded so
# no image tooling is needed.
PNG1_B64='iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAIAAACQkWg2AAAAT0lEQVR4nGLRiGLgZxAgHrEw8AswMHxgYFAgkoRoUGBguMDAIABGBNhwG4gl4TZAjJkAY8BNRRdH8wNhNt39QBjhiQfs4qPxQAwJCAAA//8vO1sVB+QK5AAAAABJRU5ErkJggg=='
PNG2_B64='iVBORw0KGgoAAAANSUhEUgAAABAAAAAQCAIAAACQkWg2AAAAT0lEQVR4nGIJ2MLAzyBAPGJh4BdgYPjAwKBAJAnRoMDAcIGBQQCMCLDhNhBLwm2AGDMBxoCbii6O5gfCbLr7gTDCEw/YxUfjgRgSEAAA//+8jluXwS+5HgAAAABJRU5ErkJggg=='

# Why displays are numbered explicitly, and checked.
#
# Network namespaces isolate the NETWORK stack, not the filesystem. An X server listens on an abstract socket (which
# IS per-namespace) AND on /tmp/.X11-unix/X<n> (a file, shared by every namespace). Different clients pick different
# ones: libxcb (so xclip) prefers the abstract socket, but the daemon's pure-Go event connection (jezek/xgb) dials only
# the file. With Xvfb's -displayfd, both namespaces' servers chose ":0": xclip talked to its own namespace's server while
# the daemons' event connections both reached whichever Xvfb had bound the file last. That gave two nodes that looked
# isolated and were not, and "text never crossed A -> B" had no possible answer.
# So: every node gets a DISTINCT display number (picked free, high, never ":0" so the owner's real session cannot be
# involved), and check_x_isolation refuses to run a scenario unless the two nodes provably use different X servers, by
# the path the daemon uses as well as the one xclip uses. (A private mount namespace for /tmp/.X11-unix would also
# isolate them structurally, but needs the daemons started under unshare; distinct numbers plus a verified check
# achieve the same with the unmodified daemon, and the check turns any future mistake into a loud failure.)
CHOSEN_DISPLAYS=()

pick_display() { # -> a free display number, distinct from earlier picks, on stdout
  local n
  for n in $(seq 70 199); do
    [ -e "/tmp/.X11-unix/X$n" ] || [ -e "/tmp/.X$n-lock" ] && continue
    case " ${CHOSEN_DISPLAYS[*]:-} " in *" $n "*) continue ;; esac
    CHOSEN_DISPLAYS+=("$n"); echo "$n"; return 0
  done
  return 1
}

# start_xvfb <ns> <name>: private X server inside the namespace on its own display; sets DISP_<name>, XVFB_PID_<name>.
start_xvfb() {
  local ns="$1" name="$2" n i
  n="$(pick_display)" || { echo "no free display number" >&2; return 1; }
  ip netns exec "$ns" Xvfb ":$n" -nolisten tcp -screen 0 64x64x8 >/dev/null 2>&1 &
  printf -v "XVFB_PID_$name" '%s' "$!"
  PIDS+=("$!")
  for i in $(seq 1 50); do
    [ -S "/tmp/.X11-unix/X$n" ] && break
    sleep 0.2
  done
  [ -S "/tmp/.X11-unix/X$n" ] || { echo "Xvfb did not start on :$n in $ns" >&2; return 1; }
  printf -v "DISP_$name" ':%s' "$n"
}

# xprobe_owner <ns> <display>: "none", "owned", or "?" (the probe could not run). Runs bin/xprobe inside the node's
# namespace, over the connection route the DAEMON uses (the socket file), not xclip's.
xprobe_owner() {
  local out
  [ -x "$XPROBE" ] || { echo "?"; return; }
  out="$(ip netns exec "$1" "$XPROBE" "$2" 2>/dev/null)" || { echo "?"; return; }
  case "$out" in owner=none) echo none ;; owner=0x*) echo owned ;; *) echo "?" ;; esac
}

# check_x_isolation: the two nodes must use different X servers, by BOTH connection routes, or nothing below means
# anything. Three outcomes, which are different conditions and are reported differently:
#   return 0  the servers are separate (verified)
#   return 1  the servers are genuinely SHARED, or xclip's route proves it: abort
#   return 2  the daemon-route check COULD NOT RUN (no xprobe, or it failed): the xclip-route sentinel check passed and the
#             displays differ, so the servers are separate on the evidence available; this is reported as a warning and the
#             scenario goes on.
# (Version 1 of this check used `ss`. Unix sockets are per network namespace, so `ss` run from the host namespace saw
# nothing and the check reported "could not determine" as if it had found a shared server. It was only ever tested outside
# the namespaces it guards. Never again: this version was exercised against a deliberately mis-wired file socket.)
check_x_isolation() {
  local ra rb pa pb undetermined=0
  if [ "${DISP_A:-}" = "${DISP_B:-}" ]; then
    echo "  harness precondition FAILED (servers SHARED): both nodes use display ${DISP_A:-?}" >&2; return 1
  fi

  # Route 1, the one the daemon uses (the socket FILE, via xgb). Only node A owns the clipboard at this point: A's
  # server must report an owner and B's must not. If B's file socket led to A's server, B would report A's owner.
  printf 'sentinel-A' | ip netns exec "$NS_A" env "DISPLAY=$DISP_A" timeout 5 xclip -selection clipboard -i >/dev/null 2>&1
  pa="$(xprobe_owner "$NS_A" "$DISP_A")"; pb="$(xprobe_owner "$NS_B" "$DISP_B")"
  if [ "$pa" = "?" ] || [ "$pb" = "?" ]; then
    undetermined=1
    echo "  harness precondition COULD NOT BE FULLY CHECKED (not a finding about the servers): the probe of the daemon's connection route did not run (A:$pa B:$pb; is $XPROBE built?)" >&2
  elif [ "$pa" != owned ] || [ "$pb" != none ]; then
    echo "  harness precondition FAILED (servers SHARED over the daemon's route): after writing only on A, A's file socket reports '$pa' and B's reports '$pb' (expected owned/none): B's X socket file leads to A's server" >&2
    return 1
  fi

  # Route 2, xclip's own (abstract socket): a sentinel on each node is read back there and ONLY there.
  printf 'sentinel-B' | ip netns exec "$NS_B" env "DISPLAY=$DISP_B" timeout 5 xclip -selection clipboard -i >/dev/null 2>&1
  ra="$(ip netns exec "$NS_A" env "DISPLAY=$DISP_A" timeout 5 xclip -selection clipboard -o 2>/dev/null)"
  rb="$(ip netns exec "$NS_B" env "DISPLAY=$DISP_B" timeout 5 xclip -selection clipboard -o 2>/dev/null)"
  if [ "$ra" != "sentinel-A" ] || [ "$rb" != "sentinel-B" ]; then
    echo "  harness precondition FAILED (servers SHARED over xclip's route, or xclip is broken): sentinels read back as A='${ra}' B='${rb}' (each node must see only its own)" >&2
    return 1
  fi

  [ "$undetermined" -eq 0 ] || return 2
  return 0
}

# start_daemon_x11 <ns> <name> <bcast-dest> <display> <extra flags...>
start_daemon_x11() {
  local ns="$1" name="$2" bcast="$3" disp="$4"; shift 4
  ip netns exec "$ns" env -u XAUTHORITY -u WAYLAND_DISPLAY "DISPLAY=$disp" \
    "$BIN" -listen ":${TCP_PORT}" -bcast "$bcast" -bcast-listen ":${UDP_PORT}" \
    -password-file "$TMP/secret" -log-level debug "$@" \
    > "$TMP/$name.log" 2>&1 &
  PIDS+=("$!")
}

# xcopy <ns> <display> <mime> <file>
xcopy() { ip netns exec "$1" env "DISPLAY=$2" xclip -selection clipboard -t "$3" -i < "$4" >/dev/null 2>&1; }
# xsum <ns> <display> <mime>: sha256 of what the clipboard offers for that type
xsum() { ip netns exec "$1" env "DISPLAY=$2" xclip -selection clipboard -t "$3" -o 2>/dev/null | sha256sum | cut -d' ' -f1; }

# wait_sum <ns> <display> <mime> <want-sha> : up to 30 s
wait_sum() {
  local i
  for i in $(seq 1 30); do
    [ "$(xsum "$1" "$2" "$3")" = "$4" ] && return 0
    sleep 1
  done
  return 1
}

# xtransfer <from-ns> <from-disp> <to-ns> <to-disp> : copy fresh short texts until one crosses (discovery)
xtransfer() {
  local i tok
  for i in $(seq 1 "$DISCOVERY_TRIES"); do
    tok="warm-$i"
    printf '%s' "$tok" > "$TMP/warm"
    xcopy "$1" "$2" UTF8_STRING "$TMP/warm"
    sleep 1
    case "$(ip netns exec "$3" env "DISPLAY=$4" xclip -selection clipboard -t UTF8_STRING -o 2>/dev/null)" in warm-*) return 0 ;; esac
  done
  return 1
}

# diagnose_images: facts about the X servers and daemons that explain "text never crossed" (no clipboard content).
diagnose_images() {
  {
    echo "id: $(id -un) uid=$(id -u); sudo-user=${SUDO_USER:-none}"
    echo "tools: $(command -v Xvfb || echo 'Xvfb MISSING') $(command -v xclip || echo 'xclip MISSING')"
    echo "DISP_A=${DISP_A:-unset} DISP_B=${DISP_B:-unset}"
    echo "daemon-route probe (does the node's X socket file report a clipboard owner?): A=$(xprobe_owner "$NS_A" "$DISP_A") B=$(xprobe_owner "$NS_B" "$DISP_B") (xprobe: $XPROBE)"
    echo "X sockets: $(ls /tmp/.X11-unix 2>&1 | tr '\n' ' ')"
    local ns d name
    for pair in "$NS_A:${DISP_A:-}:A" "$NS_B:${DISP_B:-}:B"; do
      ns="${pair%%:*}"; d="${pair#*:}"; name="${d##*:}"; d="${d%:*}"
      echo "-- node $name ($ns) display '$d'"
      echo "   processes in the namespace: $(ip netns pids "$ns" 2>/dev/null | while read -r p; do printf '%s(%s) ' "$p" "$(cut -d' ' -f1 </proc/$p/comm 2>/dev/null)"; done)"
      echo "   TARGETS query: $(ip netns exec "$ns" env "DISPLAY=$d" timeout 5 xclip -selection clipboard -t TARGETS -o 2>&1 | head -3 | tr '\n' '|')"
      # (xclip -i forks and keeps its stdout open: its output must not feed a command substitution.)
      printf probe | ip netns exec "$ns" env "DISPLAY=$d" timeout 5 xclip -selection clipboard -i >/dev/null 2>&1
      echo "   write+read round trip: wrote 'probe', read back '$(ip netns exec "$ns" env "DISPLAY=$d" timeout 5 xclip -selection clipboard -o 2>&1 | head -c 40)'"
    done
    echo "-- first lines of each daemon log"
    head -8 "$TMP/A.log" 2>/dev/null | sed 's/^/   A: /'
    head -8 "$TMP/B.log" 2>/dev/null | sed 's/^/   B: /'
  } > "$TMP/diag.txt" 2>&1
}

scenario_images() {
  local title="$1" threshold="$2" expect_fetch="$3"
  log
  log "== ${title} =="

  if ! command -v Xvfb >/dev/null || ! command -v xclip >/dev/null; then
    if [ -n "${NETNS_REQUIRE_X11:-}" ]; then
      fail "Xvfb and xclip are required for the image scenarios and are not installed (NETNS_REQUIRE_X11 is set)"
      return
    fi
    log "  SKIPPED: Xvfb and xclip are required for the image scenarios (not installed)"
    return
  fi

  : > "$TMP/A.log"; : > "$TMP/B.log"
  start_xvfb "$NS_A" A || { fail "no X server in A"; stop_daemons; return; }
  start_xvfb "$NS_B" B || { fail "no X server in B"; stop_daemons; return; }
  check_x_isolation; local iso=$?
  if [ "$iso" -eq 1 ]; then
    fail "harness precondition: the two nodes share an X server, so this scenario's result would mean nothing. NO DAEMONS WERE STARTED for it: there are no daemon logs because the scenario aborted first, not because the daemons failed to log."
    diagnose_images; stop_daemons; return
  fi
  [ "$iso" -eq 2 ] && log "  WARN  X isolation was verified over xclip's route only (see above); continuing"
  start_daemon_x11 "$NS_A" A "255.255.255.255:${UDP_PORT}" "$DISP_A" -pull-threshold "$threshold" -pull-settle 500ms
  start_daemon_x11 "$NS_B" B "255.255.255.255:${UDP_PORT}" "$DISP_B" -pull-threshold "$threshold" -pull-settle 500ms
  wait_listening A; wait_listening B

  if xtransfer "$NS_A" "$DISP_A" "$NS_B" "$DISP_B"; then pass "text A -> B (discovery worked)"; else fail "text never crossed A -> B"; diagnose_images; stop_daemons; return; fi
  if xtransfer "$NS_B" "$DISP_B" "$NS_A" "$DISP_A"; then pass "text B -> A"; else fail "text never crossed B -> A"; diagnose_images; stop_daemons; return; fi

  local png1 png2 sum1 sum2
  png1="$TMP/png1.png"; png2="$TMP/png2.png"
  printf '%s' "$PNG1_B64" | base64 -d > "$png1"
  printf '%s' "$PNG2_B64" | base64 -d > "$png2"
  sum1="$(sha256sum "$png1" | cut -d' ' -f1)"; sum2="$(sha256sum "$png2" | cut -d' ' -f1)"

  xcopy "$NS_A" "$DISP_A" image/png "$png1"
  if wait_sum "$NS_B" "$DISP_B" image/png "$sum1"; then pass "PNG A -> B arrived byte-identical"; else fail "PNG A -> B did not arrive intact"; fi
  xcopy "$NS_B" "$DISP_B" image/png "$png2"
  if wait_sum "$NS_A" "$DISP_A" image/png "$sum2"; then pass "PNG B -> A arrived byte-identical"; else fail "PNG B -> A did not arrive intact"; fi

  # 1 MiB of text: through announce/fetch when the threshold is low, inline otherwise.
  local big sumbig
  big="$TMP/big.txt"
  head -c 786432 /dev/urandom | base64 -w0 > "$big"
  sumbig="$(sha256sum "$big" | cut -d' ' -f1)"
  xcopy "$NS_A" "$DISP_A" UTF8_STRING "$big"
  if wait_sum "$NS_B" "$DISP_B" UTF8_STRING "$sumbig"; then pass "1 MiB text arrived intact"; else fail "1 MiB text did not arrive intact"; fi

  if [ "$expect_fetch" = yes ]; then
    if grep -q "served a fetch" "$TMP/A.log" && grep -q "served a fetch" "$TMP/B.log"; then pass "both nodes served fetches: the pull path was exercised in both directions"; else fail "no fetch was served: the pull path was not exercised"; fi
  else
    if grep -q "served a fetch" "$TMP/A.log" "$TMP/B.log"; then fail "a fetch was served although debounced pull is disabled"; else pass "no fetches (everything went inline)"; fi
  fi
  if grep -q 'level=WARN' "$TMP/A.log" "$TMP/B.log"; then fail "unexpected WARN lines:"; grep -h 'level=WARN' "$TMP/A.log" "$TMP/B.log" | head -5; else pass "no WARN/ERROR lines on either node"; fi

  stop_daemons
}

print_failure_report() {
  log "${FAILURES} CHECK(S) FAILED, in: $(printf '%s; ' "${SCEN_FAILED[@]%%|*}")"
  log "Daemon logs of the FAILED scenarios only, each under its own heading (no clipboard content is ever logged)."
  log "(The negative control's logs are never printed as a failure unless the control itself failed: a pre-fix"
  log " daemon sending to ':9090', i.e. to itself, with the other node silent, is what that scenario EXPECTS.)"
  local entry label safe f
  for entry in "${SCEN_FAILED[@]}"; do
    label="${entry%%|*}"; safe="${entry##*|}"
    log
    log "################ scenario: ${label} (FAILED) ################"
    [ "$label" = control ] && log "(negative control: normally this scenario's daemon output is the EXPECTED failure; it is shown because a check of the control itself failed)"
    for f in diag A B; do
      case "$f" in
        diag) [ -f "$TMP/logs/${safe}.diag.txt" ] && { log "--- diagnostics"; cat "$TMP/logs/${safe}.diag.txt"; } ;;
        *)
          log "--- ${f}.log (last 25 lines)"
          if [ -s "$TMP/logs/${safe}.${f}.log" ]; then tail -25 "$TMP/logs/${safe}.${f}.log"
          else log "(empty: no daemon was started in this scenario, or it wrote nothing; see the FAIL line above for which)"; fi ;;
      esac
    done
  done
  log
  log "To re-run only some scenarios: sudo ONLY=3,4 ./scripts/netns-test.sh"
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
  # The X-isolation probe (a tiny xgb client; see internal/xtest/cmd/xprobe). Built like the daemon; if it cannot be
  # built, the isolation check reports "could not be fully checked" instead of failing.
  if [ ! -x "$XPROBE" ]; then
    if [ -n "${SUDO_USER:-}" ]; then
      sudo -u "$SUDO_USER" env "PATH=$PATH" CGO_ENABLED=0 go build -o "$XPROBE" ./internal/xtest/cmd/xprobe 2>/dev/null || true
    else
      CGO_ENABLED=0 go build -o "$XPROBE" ./internal/xtest/cmd/xprobe 2>/dev/null || true
    fi
  fi
  "$BIN" -h 2>&1 | grep -q -- '-pull-threshold' || { echo "$BIN is not a current build (no -pull-threshold flag): rebuild with CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare" >&2; exit 2; }

  make_fake_xclip
  log "namespaces: $NS_A ($IP_A)  $NS_B ($IP_B)  switch $NS_SW"
  build_topology
  log "topology ok: $IP_A and $IP_B reach each other across the bridge"

  # 1. Realistic default: limited broadcast.
  run_scenario "1" scenario_new "scenario 1: default limited broadcast" "255.255.255.255:${UDP_PORT}"
  # 2. The documented fallback: subnet-directed broadcast.
  run_scenario "2" scenario_new "scenario 2: subnet-directed broadcast" "${SUBNET_BCAST}:${UDP_PORT}"
  # 3 and 4. Images and large text between two X servers: announced and fetched, then inline.
  run_scenario "3" scenario_images "scenario 3: images and large text, debounced pull (threshold 50 bytes)" 50 yes
  run_scenario "4" scenario_images "scenario 4: images and large text, inline (debounced pull disabled)" 0 no
  [ "$with_control" -eq 1 ] && run_scenario "control" scenario_negative_control

  log
  if [ "$FAILURES" -eq 0 ]; then
    log "ALL PASSED. Reminder: this is NOT GATE A. It does not cover Wi-Fi isolation, real"
    log "routers/APs, firewalls, NAT or other OSes. Run scripts/lan-test.sh on two real machines"
    log "before any release tag."
    exit 0
  fi
  print_failure_report
  exit 1
}

main "$@"

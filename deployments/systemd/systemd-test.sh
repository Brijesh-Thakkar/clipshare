#!/usr/bin/env bash
# Automated test of deployments/systemd/clipshare.service under the REAL systemd
# user manager, with all sandboxing directives enabled.
#
#   ./deployments/systemd/systemd-test.sh        (run as your normal user, no sudo)
#
# What it does, safely:
#  * starts a private Xvfb display (never touches your real clipboard or session);
#  * runs a transient copy of the shipped unit named clipshare-systemdtest.service
#    (only ExecStart's ports, the credential path and DISPLAY differ) on loopback
#    ports 29090/29999, so nothing is announced on your LAN;
#  * runs an unsandboxed peer daemon with a fake xclip, and syncs clipboard data in
#    BOTH directions through the sandboxed service and a real xclip + X server;
#  * checks the sandbox is really applied, the password never leaks, journald levels,
#    restart-on-crash, and that config/credential errors are NOT restart-looped;
#  * removes everything it created (unit, Xvfb, peer, temp files) on exit.
#
# Needs: systemd >= 250 user manager, Xvfb, xclip, a built bin/clipshare, journalctl.
set -uo pipefail
cd "$(dirname "$0")/../.."

UNIT_NAME="clipshare-systemdtest"
UNIT_DIR="${XDG_RUNTIME_DIR:?XDG_RUNTIME_DIR is not set; is this a user session?}/systemd/user"
SHIPPED="deployments/systemd/clipshare.service"
BIN="$(pwd)/bin/clipshare"
DISP_NUM=97
DISP=":${DISP_NUM}"
SVC_TCP=29090; SVC_UDP=29999; PEER_TCP=29091; PEER_UDP=29998
PASSWORD="systemd-test-throwaway-password-9f3a"
TOKEN_PREFIX="systemdtest-token"

TMP=""; XVFB_PID=""; PEER_PID=""
FAILURES=0
START_TS="$(date '+%Y-%m-%d %H:%M:%S')"   # scope journal queries to THIS run
pass() { printf '  PASS  %s\n' "$*"; }
fail() { printf '  FAIL  %s\n' "$*"; FAILURES=$((FAILURES + 1)); }
log()  { printf '%s\n' "$*"; }
ucmd() { systemctl --user "$@"; }
# The daemon's own journal entries for a unit during this run (systemd's own messages about the
# unit have SYSLOG_IDENTIFIER=systemd and are examined separately).
djournal() { local u="$1"; shift; journalctl --user -u "$u.service" --since "$START_TS" --no-pager "$@" SYSLOG_IDENTIFIER=clipshare 2>/dev/null; }
mjournal() { local u="$1"; shift; journalctl --user -u "$u.service" --since "$START_TS" --no-pager "$@" SYSLOG_IDENTIFIER=systemd 2>/dev/null; }

cleanup() {
  set +e
  for u in "$UNIT_NAME" "$UNIT_NAME-badconfig" "$UNIT_NAME-nocred"; do
    ucmd stop "$u.service" >/dev/null 2>&1
    ucmd reset-failed "$u.service" >/dev/null 2>&1
    rm -f "$UNIT_DIR/$u.service"
  done
  ucmd daemon-reload >/dev/null 2>&1
  [ -n "${BWPID:-}" ] && kill "$BWPID" 2>/dev/null && wait "$BWPID" 2>/dev/null
  [ -n "$PEER_PID" ] && kill "$PEER_PID" 2>/dev/null && wait "$PEER_PID" 2>/dev/null
  [ -n "$XVFB_PID" ] && kill "$XVFB_PID" 2>/dev/null && wait "$XVFB_PID" 2>/dev/null
  [ -n "$TMP" ] && rm -rf "$TMP"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

need() { command -v "$1" >/dev/null || { echo "missing required tool: $1" >&2; exit 2; }; }
need systemctl; need Xvfb; need xclip; need journalctl
[ -x "$BIN" ] || { echo "build first: CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare" >&2; exit 2; }
ucmd is-system-running >/dev/null 2>&1 || ucmd show-environment >/dev/null 2>&1 \
  || { echo "no usable systemd user manager" >&2; exit 2; }
[ "${DISPLAY:-}" != "$DISP" ] || { echo "refusing: your DISPLAY is the test display" >&2; exit 2; }
[ ! -e "/tmp/.X11-unix/X${DISP_NUM}" ] || { echo "display $DISP is already in use" >&2; exit 2; }

TMP="$(mktemp -d)"; chmod 700 "$TMP"
mkdir -p "$UNIT_DIR" "$TMP/fakebin"
printf '%s\n' "$PASSWORD" > "$TMP/password"; chmod 600 "$TMP/password"

# ---- clipboard guard: no process started by this script can touch a REAL clipboard ----------
# Every xclip reachable from the daemons under test (and from this script) is this shim, which
# refuses to run unless DISPLAY is the private Xvfb display. It is enforced structurally (PATH is
# pinned for the service and the emulated daemon), not by remembering to set DISPLAY.
REAL_XCLIP="$(command -v xclip)"
mkdir -p "$TMP/guardbin"
cat > "$TMP/guardbin/xclip" <<GUARD_EOF
#!/bin/sh
if [ "\${DISPLAY:-}" != "${DISP}" ]; then
  echo "xclip guard: refusing to touch DISPLAY=\${DISPLAY:-<unset>}; only ${DISP} (the private test display) is allowed" >&2
  exit 99
fi
exec "${REAL_XCLIP}" "\$@"
GUARD_EOF
chmod +x "$TMP/guardbin/xclip"
XCLIP="$TMP/guardbin/xclip"
GUARDED_PATH="$TMP/guardbin:/usr/local/bin:/usr/bin:/bin"

# The guard itself must work: it must refuse every display but the private one.
for bad in "${DISPLAY:-:0}" ":0" ":1" ""; do
  if DISPLAY="$bad" "$XCLIP" -selection clipboard -o >/dev/null 2>&1; then
    echo "SELF-TEST FAILED: the xclip guard allowed DISPLAY='$bad'" >&2; exit 2
  fi
done

# ---- private X server ---------------------------------------------------------
Xvfb "$DISP" -nolisten tcp -screen 0 640x480x8 >"$TMP/xvfb.log" 2>&1 &
XVFB_PID=$!
for _ in $(seq 1 50); do [ -S "/tmp/.X11-unix/X${DISP_NUM}" ] && break; sleep 0.1; done
[ -S "/tmp/.X11-unix/X${DISP_NUM}" ] || { echo "Xvfb did not start:"; cat "$TMP/xvfb.log"; exit 2; }

# ---- transient test units: the shipped file, minimal substitutions -------------
make_unit() { # <name> <exec-flags> <credential-path>
  local name="$1" flags="$2" cred="$3"
  sed -e "s|^LoadCredential=.*|LoadCredential=password:${cred}|" \
      -e "s|^ExecStart=.*|ExecStart=${BIN} -password-file %d/password ${flags}|" \
      -e "s|^\[Service\]|[Service]\nEnvironment=DISPLAY=${DISP}\nEnvironment=PATH=${GUARDED_PATH}\nUnsetEnvironment=XAUTHORITY WAYLAND_DISPLAY|" \
      -e '/^\[Install\]/,$d' \
      "$SHIPPED" > "$UNIT_DIR/$name.service"
}
GOOD_FLAGS="-listen 127.0.0.1:${SVC_TCP} -bcast-listen 127.0.0.1:${SVC_UDP} -bcast 127.0.0.1:${PEER_UDP} -log-level debug"
make_unit "$UNIT_NAME" "$GOOD_FLAGS" "$TMP/password"
make_unit "$UNIT_NAME-badconfig" "-listen not-an-address" "$TMP/password"
make_unit "$UNIT_NAME-nocred" "$GOOD_FLAGS" "$TMP/does-not-exist"
ucmd daemon-reload

# ---- unsandboxed peer with a fake xclip ----------------------------------------
cat > "$TMP/fakebin/xclip" <<'EOF'
#!/bin/sh
case "$*" in
  *TARGETS*) [ -s "$FAKE_CLIP_FILE" ] || exit 1; echo UTF8_STRING ;;
  *" -o"*) [ -s "$FAKE_CLIP_FILE" ] || exit 1; cat "$FAKE_CLIP_FILE" ;;
  *" -i"*) cat > "$FAKE_CLIP_FILE.tmp" && mv "$FAKE_CLIP_FILE.tmp" "$FAKE_CLIP_FILE" ;;
esac
EOF
chmod +x "$TMP/fakebin/xclip"; : > "$TMP/peer-clip"
# The peer's "clipboard" is a file behind a fake xclip, so it must POLL (-clipboard-backend xclip): in
# the default event mode it would subscribe to whatever X server $DISPLAY names (here the session's REAL one)
# and never notice the file change. DISPLAY=:fake guarantees it cannot reach a real display.
env "PATH=$TMP/fakebin:$PATH" "FAKE_CLIP_FILE=$TMP/peer-clip" "DISPLAY=:fake" \
  "$BIN" -listen "127.0.0.1:${PEER_TCP}" -bcast-listen "127.0.0.1:${PEER_UDP}" -bcast "127.0.0.1:${SVC_UDP}" \
  -password-file "$TMP/password" -interval 200ms -clipboard-backend xclip -log-level debug >"$TMP/peer.log" 2>&1 &
PEER_PID=$!

exchange_both_ways() { # <label>
  local label="$1" tries=25 ok=0 i tok
  for i in $(seq 1 $tries); do                    # peer -> daemon -> X clipboard
    tok="${TOKEN_PREFIX}-p2s-${label}-$i"
    printf '%s' "$tok" > "$TMP/peer-clip.new" && mv "$TMP/peer-clip.new" "$TMP/peer-clip"
    sleep 1
    if [ "$(DISPLAY=$DISP "$XCLIP" -selection clipboard -o 2>/dev/null)" = "$tok" ]; then ok=1; break; fi
  done
  [ $ok = 1 ] && pass "$label: peer -> daemon -> X clipboard (attempt $i)" || fail "$label: peer -> daemon never reached the X clipboard"
  ok=0
  for i in $(seq 1 $tries); do                    # X clipboard -> daemon -> peer
    tok="${TOKEN_PREFIX}-s2p-${label}-$i"
    printf '%s' "$tok" | DISPLAY=$DISP "$XCLIP" -selection clipboard -i
    sleep 1
    if [ "$(cat "$TMP/peer-clip" 2>/dev/null)" = "$tok" ]; then ok=1; break; fi
  done
  [ $ok = 1 ] && pass "$label: X clipboard -> daemon -> peer (attempt $i)" || fail "$label: X clipboard -> daemon never reached the peer"
}

# ============================================================================
log "== start the sandboxed service =="
ucmd start "$UNIT_NAME.service" 2>"$TMP/start.err" || { fail "service failed to start: $(cat "$TMP/start.err")"; ucmd status "$UNIT_NAME" --no-pager -l | tail -15; exit 1; }
sleep 1
if [ "$(ucmd is-active "$UNIT_NAME.service")" = active ]; then pass "service is active"; else fail "service is not active"; ucmd status "$UNIT_NAME" --no-pager -l | tail -15; exit 1; fi
MAINPID="$(ucmd show -p MainPID --value "$UNIT_NAME.service")"

log "== readiness (Type=notify / sd_notify) =="
[ "$(ucmd show -p Type --value "$UNIT_NAME.service")" = notify ] && pass "unit is Type=notify" || fail "unit is not Type=notify"
# `systemctl start` returned, so READY=1 was received. It must mean the daemon is ALREADY serving:
# connect immediately, with no waiting.
if (exec 3<>"/dev/tcp/127.0.0.1/${SVC_TCP}") 2>/dev/null; then pass "port ${SVC_TCP} accepts connections the moment 'start' returns"; else fail "start returned but the daemon is not listening yet"; fi
if ucmd show -p StatusText --value "$UNIT_NAME.service" | grep -q 'listening on'; then pass "systemctl status shows the daemon's status line ($(ucmd show -p StatusText --value "$UNIT_NAME.service"))"; else fail "no status line from the daemon"; fi

log "== sandbox is really applied (not just accepted) =="
if grep -q '^NoNewPrivs:[[:space:]]*1' "/proc/$MAINPID/status"; then pass "NoNewPrivs=1 on the daemon process"; else fail "NoNewPrivs not set"; fi
if grep -q '^Seccomp:[[:space:]]*2' "/proc/$MAINPID/status"; then pass "seccomp filter active"; else fail "no seccomp filter"; fi
# Mount-namespace sandboxing (ProtectSystem/ProtectHome/...) only works if the
# user manager may create a mount namespace. Probe whether it really does here,
# instead of trusting that a directive being ACCEPTED means it is APPLIED.
MOUNTNS_EFFECTIVE=0
probe="/var/tmp/.clipshare-systemdtest-probe-$$"
if systemd-run --user --wait --collect -P -q -p ProtectSystem=strict /bin/sh -c "touch '$probe' 2>/dev/null && rm -f '$probe'" >/dev/null 2>&1; then
  MOUNTNS_EFFECTIVE=0
else
  MOUNTNS_EFFECTIVE=1
fi
rm -f "$probe"
if [ "$MOUNTNS_EFFECTIVE" = 1 ]; then
  # mountinfo fields: id parent maj:min root MOUNTPOINT OPTIONS ...
  if awk '$5 == "/" {print $6}' "/proc/$MAINPID/mountinfo" | head -1 | grep -qE '(^|,)ro(,|$)'; then
    pass "root filesystem is read-only for the service (ProtectSystem=strict is effective)"
  else
    fail "ProtectSystem=strict is effective on this system but the service's root is not read-only"
  fi
else
  printf '  NOTE  mount-namespace sandboxing is NOT effective on this system (systemd accepts\n'
  printf '        ProtectSystem/ProtectHome but silently ignores them for user units, typically because\n'
  printf '        unprivileged user namespaces are restricted). Those directives are NOT being verified\n'
  printf '        as enforced here; see the bubblewrap emulation below.\n'
fi
for prop in ProtectSystem=strict ProtectHome=read-only MemoryDenyWriteExecute=yes RestrictNamespaces=yes LockPersonality=yes NoNewPrivileges=yes; do
  if [ "$(ucmd show -p "${prop%%=*}" --value "$UNIT_NAME.service")" = "${prop#*=}" ]; then pass "${prop}"; else fail "${prop} not in effect"; fi
done

# Safety: the daemon under test must talk to the PRIVATE X server, never the real desktop.
if tr '\0' '\n' < "/proc/$MAINPID/environ" | grep -qx "PATH=$GUARDED_PATH"; then pass "service PATH is pinned to the clipboard guard"; else fail "service PATH is not pinned to the guard"; fi
if tr '\0' '\n' < "/proc/$MAINPID/environ" | grep -qx "DISPLAY=$DISP"; then pass "service uses the private X display $DISP (your real clipboard is untouched)"; else fail "service is NOT using $DISP"; fi

log "== the password never leaks =="
CMDLINE="$(tr '\0' ' ' < "/proc/$MAINPID/cmdline")"
ENVIRON="$(tr '\0' '\n' < "/proc/$MAINPID/environ" 2>/dev/null)"
SHOW="$(ucmd show "$UNIT_NAME.service")"
if printf '%s' "$CMDLINE" | grep -q "$PASSWORD"; then fail "password is on the command line"; else pass "not in /proc/PID/cmdline"; fi
if printf '%s' "$ENVIRON" | grep -q "$PASSWORD"; then fail "password is in the environment"; else pass "not in /proc/PID/environ"; fi
if printf '%s' "$SHOW" | grep -q "$PASSWORD"; then fail "password visible in 'systemctl show'"; else pass "not in 'systemctl show'"; fi
if printf '%s' "$CMDLINE" | grep -q -- '-password-file /.*credentials'; then pass "password is read from a systemd credential file"; else fail "unexpected cmdline: $CMDLINE"; fi

log "== clipboard sync in both directions (real xclip + X server, seccomp/NNP sandbox ON) =="
exchange_both_ways systemd

log "== journald: levels, no secrets =="
if ucmd is-active "$UNIT_NAME.service" >/dev/null; then :; fi
sleep 1
JOUT="$(djournal "$UNIT_NAME" -o cat)"
if printf '%s' "$JOUT" | grep -q 'clipshare listening on'; then pass "service logs reach the journal"; else fail "no service logs in the journal"; printf '%s\n' "$JOUT" | tail -5; fi
if djournal "$UNIT_NAME" -p 7 -o cat | grep -q 'level=DEBUG'; then pass "debug lines are journal priority 7"; else fail "debug lines not found at -p 7"; fi
WARNS="$(djournal "$UNIT_NAME" -p warning -o cat | grep -c 'level=')"
[ "$WARNS" -eq 0 ] && pass "no warning-or-worse entries during normal sync (journalctl -p warning is clean)" || { fail "$WARNS unexpected warning entries"; djournal "$UNIT_NAME" -p warning -o cat | head -5; }
if printf '%s' "$JOUT" | grep -q -e "$TOKEN_PREFIX" -e "$PASSWORD"; then fail "clipboard content or password found in the journal"; else pass "no clipboard content or password in the journal"; fi
if printf '%s' "$JOUT" | grep -qE '^<[0-9]>'; then fail "raw <N> priority prefixes leaked into the message text"; else pass "priority prefixes are consumed by systemd, not shown"; fi

SYSWARN="$(mjournal "$UNIT_NAME" -p warning -o cat | grep -i 'ignor' | sort -u)"
if [ -n "$SYSWARN" ]; then
  printf '  NOTE  systemd itself reports ignoring sandbox directives for this unit on this system:\n'
  printf '%s\n' "$SYSWARN" | sed 's/^/        /'
fi

log "== restart on crash =="
OLDPID="$MAINPID"
kill -9 "$OLDPID"
newpid=""
for _ in $(seq 1 20); do
  sleep 1
  newpid="$(ucmd show -p MainPID --value "$UNIT_NAME.service")"
  [ -n "$newpid" ] && [ "$newpid" != 0 ] && [ "$newpid" != "$OLDPID" ] && break
done
if [ -n "$newpid" ] && [ "$newpid" != 0 ] && [ "$newpid" != "$OLDPID" ]; then pass "restarted after kill -9 (new pid $newpid)"; else fail "service did not restart after kill -9"; fi

log "== configuration errors are NOT restart-looped =="
for variant in badconfig nocred; do
  if ucmd start "$UNIT_NAME-$variant.service" >/dev/null 2>&1; then fail "$variant: 'systemctl start' reported success for a daemon that never became ready"; else pass "$variant: 'systemctl start' reports the failed start (never became ready)"; fi
  sleep 9    # longer than RestartSec=5: a restart loop would have shown by now
  st="$(ucmd show -p ActiveState --value "$UNIT_NAME-$variant.service")"
  nr="$(ucmd show -p NRestarts --value "$UNIT_NAME-$variant.service")"
  res="$(ucmd show -p Result --value "$UNIT_NAME-$variant.service")"
  if [ "$st" = failed ] && [ "$nr" = 0 ]; then pass "$variant: stays failed, 0 restarts (result: $res)"; else fail "$variant: state=$st restarts=$nr result=$res"; fi
done
reason="$(djournal "$UNIT_NAME-badconfig" -o cat | grep -c 'listen_addr')"
[ "$reason" -ge 1 ] && pass "badconfig: the journal says why (mentions listen_addr)" || fail "badconfig: no explanation in the journal"

if [ "$MOUNTNS_EFFECTIVE" = 0 ]; then
  log "== emulated mount sandbox (bubblewrap): read-only root and home =="
  if command -v bwrap >/dev/null && bwrap --ro-bind / / --dev-bind /dev /dev --proc /proc true 2>/dev/null; then
    ucmd stop "$UNIT_NAME.service" >/dev/null 2>&1
    : > "$TMP/bw.log"
    # The same restrictions ProtectSystem=strict + ProtectHome=read-only impose: everything
    # read-only except /dev, /proc (and the credential-style secret passed as a read-only file).
    # DISPLAY must point at the PRIVATE Xvfb: inheriting the caller's real DISPLAY would
    # make the daemon read and overwrite the real desktop clipboard.
    bwrap --die-with-parent --unshare-pid --ro-bind / / --dev-bind /dev /dev --proc /proc \
      env -u XAUTHORITY -u WAYLAND_DISPLAY "DISPLAY=$DISP" "PATH=$GUARDED_PATH" "$BIN" -password-file "$TMP/password" -listen "127.0.0.1:${SVC_TCP}" -bcast-listen "127.0.0.1:${SVC_UDP}" \
      -bcast "127.0.0.1:${PEER_UDP}" -log-level debug >"$TMP/bw.log" 2>&1 &
    BWPID=$!
    sleep 1
    if bwrap --ro-bind / / --dev-bind /dev /dev --proc /proc /bin/sh -c "touch '$HOME/.cs-probe' 2>/dev/null || touch /var/tmp/.cs-probe 2>/dev/null"; then
      fail "emulation is not read-only; the check below would prove nothing"
    else
      pass "emulation confirmed: writes to \$HOME and /var/tmp fail"
    fi
    exchange_both_ways bwrap-ro
    if [ "$FAILURES" -gt 0 ]; then log "--- emulated daemon log:"; tail -8 "$TMP/bw.log"; fi
    kill "$BWPID" 2>/dev/null; wait "$BWPID" 2>/dev/null
  else
    printf '  SKIP  bubblewrap is not usable here, so read-only-root behaviour is UNVERIFIED\n'
  fi
fi

log "== clean stop =="
ucmd start "$UNIT_NAME.service" >/dev/null 2>&1; sleep 2
ucmd stop "$UNIT_NAME.service"
[ "$(ucmd is-active "$UNIT_NAME.service")" = inactive ] && pass "stops cleanly" || fail "did not stop"
# journald can lag the process exit slightly; poll briefly rather than race it.
stopped=0
for _ in $(seq 1 20); do
  if djournal "$UNIT_NAME" -o cat | grep -q 'clipshare stopped'; then stopped=1; break; fi
  sleep 0.5
done
[ $stopped = 1 ] && pass "logged an orderly shutdown" || fail "no orderly-shutdown line"

log
if [ "$FAILURES" -eq 0 ]; then
  log "ALL PASSED (see any NOTE/SKIP lines above for what was not verified). Not covered here: logout/login and reboot persistence (checked once by hand on GNOME with Linger=yes; Linger=no and other desktops are untested) - see the manual checklist in the README and docs/STATUS.md."
  exit 0
fi
log "$FAILURES CHECK(S) FAILED"
log "--- peer.log tail"; tail -5 "$TMP/peer.log"
exit 1

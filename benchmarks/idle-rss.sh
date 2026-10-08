#!/bin/bash
# Idle memory of a daemon binary: runs it as a plain child process against a private Xvfb (never your real clipboard) and prints
# /proc memory figures (resident, anonymous, file-backed, peak) at the given ages in seconds. Touches no system service.
#   benchmarks/idle-rss.sh BINARY PORT [SECONDS...]       e.g.  benchmarks/idle-rss.sh bin/clipshare 21000 2 8 20 45 75
# Uses PORT (TCP) and PORT+1 (UDP) on loopback. See docs/MEASUREMENTS.md section 7.
set -u
BIN=$(readlink -f "$1"); P=$2; shift 2
SAMPLES=${@:-2 8 20 45 75}
D=$(mktemp -d); trap 'rm -rf "$D"' EXIT
V=$(basename "$BIN")
printf 'a-long-random-test-password-for-memory\n' > "$D/pw"; chmod 600 "$D/pw"

Xvfb -displayfd 3 -nolisten tcp -screen 0 64x64x8 3>"$D/disp" >/dev/null 2>&1 &
XP=$!
for i in $(seq 50); do [ -s "$D/disp" ] && break; sleep 0.1; done
DISP=:$(head -1 "$D/disp")

DISPLAY=$DISP HOME=$D "$BIN" -listen 127.0.0.1:$P -bcast-listen 127.0.0.1:$((P+1)) -bcast 127.0.0.1:9 \
  -password-file "$D/pw" -log-level info >"$D/log" 2>&1 &
PID=$!
START=$(date +%s)
echo "== $V pid=$PID"
for t in $SAMPLES; do
  while [ $(( $(date +%s) - START )) -lt "$t" ]; do sleep 0.3; done
  if ! kill -0 $PID 2>/dev/null; then echo "daemon exited:"; cat "$D/log"; break; fi
  rss=$(awk '/^VmRSS/{print $2}' /proc/$PID/status); hwm=$(awk '/^VmHWM/{print $2}' /proc/$PID/status)
  anon=$(awk '/^RssAnon/{print $2}' /proc/$PID/status); file=$(awk '/^RssFile/{print $2}' /proc/$PID/status)
  echo "t=${t}s VmRSS=$((rss/1024)) MiB (anon $((anon/1024)), file $((file/1024))) peak(VmHWM)=$((hwm/1024)) MiB"
done
kill $PID 2>/dev/null; wait $PID 2>/dev/null
kill $XP 2>/dev/null; wait $XP 2>/dev/null
true

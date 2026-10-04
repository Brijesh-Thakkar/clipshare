#!/usr/bin/env bash
# Runs scripts/lan-test.sh's whole matrix on ONE machine: two daemons on loopback, each with its own private
# Xvfb display and the real xclip, driven through the script exactly as two people would drive it.
#
# This is NOT Gate A (no real network, no real desktop). It exists so the first real two-machine run is not also
# the first run of the script: it checks that the script's items, expectations and pass criteria work.
#
#   ./scripts/lan-test-selfcheck.sh        (needs Xvfb, xclip, python3; builds bin/clipshare if missing)
set -uo pipefail
cd "$(dirname "$0")/.."

for t in Xvfb xclip python3 sha256sum base64 seq; do command -v "$t" >/dev/null || { echo "missing $t" >&2; exit 2; }; done
[ -x bin/clipshare ] || { mkdir -p bin; CGO_ENABLED=0 go build -o bin/clipshare ./cmd/clipshare || exit 2; }

TMP="$(mktemp -d)"; PIDS=(); FAIL=0
cleanup() { if [ "$FAIL" -ne 0 ]; then mkdir -p /tmp/lan-selfcheck-logs && cp "$TMP"/*.log /tmp/lan-selfcheck-logs/ 2>/dev/null; echo "logs kept in /tmp/lan-selfcheck-logs"; fi; for p in "${PIDS[@]:-}"; do [ -n "$p" ] && kill "$p" 2>/dev/null; done; wait 2>/dev/null; rm -rf "$TMP"; }
trap cleanup EXIT

xvfb() { # sets XDISP. (Not called in $(...): a subshell would lose PIDS+=, and the Xvfb would outlive the script.)
  local f="$TMP/d$1"; : > "$f"
  Xvfb -displayfd 3 -nolisten tcp -screen 0 64x64x8 3>"$f" >/dev/null 2>&1 &
  PIDS+=("$!")
  for _ in $(seq 50); do [ -s "$f" ] && break; sleep 0.2; done
  XDISP=":$(head -1 "$f")"
}
xvfb a; DA="$XDISP"; xvfb b; DB="$XDISP"; export DA DB TMP
echo "private displays: A=$DA B=$DB"

# Two nodes on loopback that find each other by pointing their broadcasts at each other's discovery port.
export LANTEST_BCAST_A="127.0.0.1:19998" LANTEST_BCAST_B="127.0.0.1:19999"
DISPLAY=$DA LANTEST_TCP=19090 LANTEST_UDP=19999 LANTEST_BCAST="$LANTEST_BCAST_A" LANTEST_LOG="$TMP/a.log" ./scripts/lan-test.sh run >"$TMP/a.out" 2>&1 &
PIDS+=("$!")
DISPLAY=$DB LANTEST_TCP=19091 LANTEST_UDP=19998 LANTEST_BCAST="$LANTEST_BCAST_B" LANTEST_LOG="$TMP/b.log" ./scripts/lan-test.sh run >"$TMP/b.out" 2>&1 &
PIDS+=("$!")
sleep 2

A() { DISPLAY=$DA LANTEST_LOG="$TMP/a.log" LANTEST_WAIT=60 ./scripts/lan-test.sh "$@"; }
B() { DISPLAY=$DB LANTEST_LOG="$TMP/b.log" LANTEST_WAIT=60 ./scripts/lan-test.sh "$@"; }
step() { # <label> <cmd...>
  local label="$1" t0; shift; t0=$(date +%s)
  if "$@" >"$TMP/step.out" 2>&1; then echo "  ok    $label ($(( $(date +%s) - t0 ))s)"; else echo "  FAIL  $label"; sed 's/^/        /' "$TMP/step.out" | tail -5; FAIL=$((FAIL + 1)); fi
}
served() { grep -c 'served a fetch' "$TMP/$1.log" || true; }

# Discovery takes a few beacon intervals; the first text transfer may need repeating, as a person would.
for i in 1 2 3 4 5 6 7 8; do A set text >/dev/null 2>&1; LANTEST_WAIT=6 B expect text >/dev/null 2>&1 && break; done

echo "matrix:"
step "1  text A->B"             bash -c "$(declare -f A B); A set text >/dev/null; B expect text"
step "2  text B->A"             bash -c "$(declare -f A B); B set text >/dev/null; A expect text"
step "3  image-small 1 A->B"    bash -c "$(declare -f A B); A set image-small 1 >/dev/null; B expect image-small 1"
step "4  image-small 2 B->A"    bash -c "$(declare -f A B); B set image-small 2 >/dev/null; A expect image-small 2"
step "5  text-large A->B"       bash -c "$(declare -f A B); A set text-large >/dev/null; B expect text-large"
step "6  image-large 2 B->A"    bash -c "$(declare -f A B); B set image-large 2 >/dev/null; A expect image-large 2"
step "7  image-large 1 A->B"    bash -c "$(declare -f A B); A set image-large 1 >/dev/null; B expect image-large 1"
sleep 1
before="$(served a)"
step "8  burst A->B"            bash -c "$(declare -f A B); A set burst >/dev/null; B expect burst"
sleep 4   # the settle delay has passed (2 s default)
after="$(served a)"

echo "criteria:"
chk() { if [ "$2" = ok ]; then echo "  ok    $1"; else echo "  FAIL  $1"; FAIL=$((FAIL + 1)); fi; }
[ "$(served a)" -ge 3 ] && chk "A served >= 3 fetches ($(served a))" ok || chk "A served >= 3 fetches ($(served a))" no
[ "$(served b)" -ge 1 ] && chk "B served >= 1 fetch ($(served b))" ok || chk "B served >= 1 fetch ($(served b))" no
[ $((after - before)) -eq 1 ] && chk "the burst cost A exactly one served fetch" ok || chk "the burst cost A $((after - before)) served fetches (want 1)" no
for n in a b; do
  w="$(grep -c 'level=WARN\|level=ERROR' "$TMP/$n.log" || true)"
  [ "$w" -eq 0 ] && chk "$n: no WARN/ERROR lines" ok || { chk "$n: $w WARN/ERROR lines" no; grep 'level=WARN\|level=ERROR' "$TMP/$n.log" | head -3 | cut -c1-200; }
  grep -q "peer=127.0.0.1:1909" "$TMP/$n.log" && chk "$n sent to its peer" ok || chk "$n sent to its peer" no
done
A report >/dev/null 2>&1 && chk "report runs" ok || chk "report runs" no

if [ "$FAIL" -eq 0 ]; then echo "SELF-CHECK PASSED (one machine, loopback: this is not Gate A)"; else echo "$FAIL CHECK(S) FAILED"; exit 1; fi

#!/usr/bin/env bash
# Install, uninstall or inspect the ClipShare systemd USER service.
#
#   ./deployments/systemd/install.sh install [--binary PATH] [--generate-password] [--no-enable]
#   ./deployments/systemd/install.sh uninstall [--purge]
#   ./deployments/systemd/install.sh status
#
# Run it as your normal user (never with sudo): this is a per-user service.
#
# install:
#   * copies the binary to ~/.local/bin/clipshare (default source ./bin/clipshare, built
#     CGO-free from source if it does not exist);
#   * copies the unit to ~/.config/systemd/user/clipshare.service;
#   * requires the shared password file ~/.config/clipshare/password (mode 0600). Create it
#     yourself (the SAME content on every device) or pass --generate-password to create a
#     random one, which you then copy to your other devices over a channel you trust;
#   * reloads systemd and enables + starts the service (skip with --no-enable).
# uninstall: stops and disables the service and removes the binary and unit. The password and
#   config are kept unless --purge is given.
#
# Test/CI overrides (all optional): CLIPSHARE_BIN_DIR, CLIPSHARE_UNIT_DIR, CLIPSHARE_CONFIG_DIR,
# and CLIPSHARE_NO_SYSTEMCTL=1 (never call systemctl). The unit's ExecStart assumes the default
# bin directory, so overriding it is only meaningful for tests.
set -euo pipefail

SRC_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
BIN_DIR="${CLIPSHARE_BIN_DIR:-$HOME/.local/bin}"
UNIT_DIR="${CLIPSHARE_UNIT_DIR:-$HOME/.config/systemd/user}"
CONFIG_DIR="${CLIPSHARE_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/clipshare}"
PASSWORD_FILE="$CONFIG_DIR/password"
UNIT=clipshare.service

die() { echo "ERROR: $*" >&2; exit 1; }
note() { echo "$*"; }

sysctl_user() {
  if [ "${CLIPSHARE_NO_SYSTEMCTL:-0}" = 1 ]; then
    echo "(skipping: systemctl --user $*)"
    return 0
  fi
  systemctl --user "$@"
}

refuse_root() {
  [ "$(id -u)" -ne 0 ] || die "do not run this as root: it installs a per-user service into your own home"
}

cmd_install() {
  local binary="$SRC_DIR/bin/clipshare" gen=0 enable=1
  while [ $# -gt 0 ]; do
    case "$1" in
      --binary) binary="${2:?--binary needs a path}"; shift 2 ;;
      --generate-password) gen=1; shift ;;
      --no-enable) enable=0; shift ;;
      *) die "unknown option: $1" ;;
    esac
  done
  refuse_root

  # 1. binary
  if [ ! -x "$binary" ]; then
    command -v go >/dev/null || die "$binary not found and 'go' is not installed to build it"
    note "building $binary (CGO-free)..."
    mkdir -p "$(dirname "$binary")"
    (cd "$SRC_DIR" && CGO_ENABLED=0 go build -o "$binary" ./cmd/clipshare)
  fi
  "$binary" -h 2>&1 | grep -q -- '-password-file' || die "$binary is not a current clipshare build (no -password-file flag)"

  # 2. password: must exist and be private BEFORE the service can start
  umask 077
  mkdir -p "$CONFIG_DIR"; chmod 700 "$CONFIG_DIR"
  if [ ! -e "$PASSWORD_FILE" ]; then
    if [ "$gen" = 1 ]; then
      head -c 24 /dev/urandom | base64 > "$PASSWORD_FILE"
      chmod 600 "$PASSWORD_FILE"
      note "Generated a random password in $PASSWORD_FILE"
      note "Every device must use the SAME password: copy this file to your other devices"
      note "(for example with scp) and keep it mode 0600. Do not paste it into chat or email."
    else
      die "no password file at $PASSWORD_FILE. Create it (same content on every device):
    umask 077; head -c 24 /dev/urandom | base64 > $PASSWORD_FILE
  or re-run with --generate-password. Use 20+ random characters; see the README."
    fi
  else
    [ -f "$PASSWORD_FILE" ] || die "$PASSWORD_FILE is not a regular file"
    mode="$(stat -c '%a' "$PASSWORD_FILE")"
    if [ $((8#$mode & 8#077)) -ne 0 ]; then
      die "$PASSWORD_FILE has mode $mode; it must not be accessible to group or others (run: chmod 600 $PASSWORD_FILE)"
    fi
    [ -s "$PASSWORD_FILE" ] || die "$PASSWORD_FILE is empty"
  fi

  # 3. files
  mkdir -p "$BIN_DIR" "$UNIT_DIR"
  install -m 0755 "$binary" "$BIN_DIR/clipshare"
  install -m 0644 "$SRC_DIR/deployments/systemd/$UNIT" "$UNIT_DIR/$UNIT"
  note "installed $BIN_DIR/clipshare and $UNIT_DIR/$UNIT"

  # 4. activate
  sysctl_user daemon-reload
  if [ "$enable" = 1 ]; then
    if [ "${CLIPSHARE_NO_SYSTEMCTL:-0}" != 1 ] && ! systemctl --user show-environment | grep -q '^DISPLAY='; then
      echo "WARNING: DISPLAY is not set in the systemd user environment, so the service cannot reach the clipboard." >&2
      echo "         Inside your graphical session run:  systemctl --user import-environment DISPLAY XAUTHORITY WAYLAND_DISPLAY" >&2
    fi
    sysctl_user enable --now "$UNIT"
    note "enabled and started. Check it with: systemctl --user status clipshare   |   journalctl --user -u clipshare -f"
  else
    note "not enabled (--no-enable). Start it with: systemctl --user enable --now clipshare"
  fi
}

cmd_uninstall() {
  local purge=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --purge) purge=1; shift ;;
      *) die "unknown option: $1" ;;
    esac
  done
  refuse_root

  sysctl_user disable --now "$UNIT" 2>/dev/null || true
  rm -f "$UNIT_DIR/$UNIT" "$BIN_DIR/clipshare"
  sysctl_user daemon-reload
  sysctl_user reset-failed "$UNIT" 2>/dev/null || true
  note "removed the service, the unit file and the binary"

  if [ "$purge" = 1 ]; then
    rm -rf "$CONFIG_DIR"
    note "purged $CONFIG_DIR (password and config)"
  else
    note "kept $CONFIG_DIR (password and config); remove it with: uninstall --purge"
  fi
}

cmd_status() {
  echo "binary:   $([ -x "$BIN_DIR/clipshare" ] && echo "$BIN_DIR/clipshare" || echo "not installed")"
  echo "unit:     $([ -f "$UNIT_DIR/$UNIT" ] && echo "$UNIT_DIR/$UNIT" || echo "not installed")"
  if [ -f "$PASSWORD_FILE" ]; then
    echo "password: $PASSWORD_FILE (mode $(stat -c '%a' "$PASSWORD_FILE"))"
  else
    echo "password: MISSING ($PASSWORD_FILE)"
  fi
  if [ "${CLIPSHARE_NO_SYSTEMCTL:-0}" != 1 ]; then
    echo "enabled:  $(systemctl --user is-enabled "$UNIT" 2>/dev/null || echo no)"
    echo "active:   $(systemctl --user is-active "$UNIT" 2>/dev/null || echo no)"
  fi
}

case "${1:-}" in
  install)   shift; cmd_install "$@" ;;
  uninstall) shift; cmd_uninstall "$@" ;;
  status)    cmd_status ;;
  *) echo "usage: $0 {install [--binary PATH] [--generate-password] [--no-enable] | uninstall [--purge] | status}" >&2; exit 2 ;;
esac

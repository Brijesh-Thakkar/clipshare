#!/usr/bin/env bash
# Builds the release tarballs: linux/amd64 and linux/arm64, CGO-free, with the version stamped in, plus SHA256SUMS.
#   ./scripts/build-release.sh [VERSION [OUTDIR]]        (defaults: `git describe --tags --always --dirty`, ./dist)
# Each tarball holds the binary, LICENSE, THIRD_PARTY_LICENSES (required: a statically linked binary carries third-party code), README, CHANGELOG, SECURITY and the
# systemd unit and installer. The command inside is the one documented in the README. This script does not tag, upload or publish anything.
set -euo pipefail
cd "$(dirname "$0")/.."

version="${1:-$(git describe --tags --always --dirty)}"
out="${2:-dist}"
commit="$(git rev-parse --short HEAD)"
date="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

for f in LICENSE THIRD_PARTY_LICENSES README.md CHANGELOG.md SECURITY.md deployments/systemd/clipshare.service deployments/systemd/install.sh; do
  [ -f "$f" ] || { echo "ERROR: $f is missing; a release must ship it" >&2; exit 1; }
done

mkdir -p "$out"
out="$(cd "$out" && pwd)"
stage="$(mktemp -d)"
trap 'rm -rf "$stage"' EXIT

for arch in amd64 arm64; do
  name="clipshare-${version}-linux-${arch}"
  dir="$stage/$name"
  mkdir -p "$dir/deployments/systemd"

  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w -X main.version=${version} -X main.commit=${commit} -X main.date=${date}" \
    -o "$dir/clipshare" ./cmd/clipshare

  cp LICENSE THIRD_PARTY_LICENSES README.md CHANGELOG.md SECURITY.md "$dir/"
  cp deployments/systemd/clipshare.service deployments/systemd/install.sh "$dir/deployments/systemd/"

  # Contents at the top of the archive (no wrapping directory), sorted, with fixed ownership: the same inputs give the same file list.
  tar -C "$dir" --sort=name --owner=0 --group=0 --numeric-owner -czf "$out/${name}.tar.gz" .
  echo "built $out/${name}.tar.gz"
done

(cd "$out" && sha256sum clipshare-"${version}"-linux-*.tar.gz > SHA256SUMS)
echo "wrote $out/SHA256SUMS"

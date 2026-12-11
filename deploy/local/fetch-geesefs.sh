#!/bin/sh
# Installs the pinned GeeseFS release the agent mounts volumes with,
# verifying its digest: at bin/geesefs for amd64, the default, and at
# bin/geesefs-arm64 for arm64.
#
# Usage: deploy/local/fetch-geesefs.sh [amd64|arm64]
set -eu
cd "$(dirname "$0")/../.."
version=v0.43.9
arch="${1:-amd64}"
case "$arch" in
  amd64) out=bin/geesefs sha256=8253f0bad8070f504b3ca94a76919d9617252e7ffae04efca9ca54d5cfbaaca8 ;;
  arm64) out=bin/geesefs-arm64 sha256=d2a47ea0833c2369e1f7ba92cada1c8caadd0e91144f4219fd0ce6a483e52461 ;;
  *) echo "unsupported architecture $arch" >&2; exit 2 ;;
esac
if [ -x "$out" ] && echo "$sha256  $out" | sha256sum -c - >/dev/null 2>&1; then
  exit 0
fi
mkdir -p bin
curl -fsSL -o "$out.tmp" "https://github.com/yandex-cloud/geesefs/releases/download/$version/geesefs-linux-$arch"
echo "$sha256  $out.tmp" | sha256sum -c - >/dev/null
chmod +x "$out.tmp"
mv "$out.tmp" "$out"

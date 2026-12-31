#!/usr/bin/env bash
# Usage: deploy/agent/build-bundle.sh [--arch amd64,arm64] [--python "3.12 3.13"] <out_dir> <version>
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
arches=amd64
pythons=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --arch) arches="$2"; shift 2 ;;
    --python) read -r -a pythons <<<"$2"; shift 2 ;;
    -*) echo "unknown flag $1" >&2; exit 2 ;;
    *) break ;;
  esac
done
if [[ $# -ne 2 ]]; then
  echo "usage: $0 [--arch amd64,arm64] [--python \"3.12 3.13\"] <out_dir> <version>" >&2
  exit 2
fi
out="$1"
version="$2"
if [[ ! "$version" =~ ^[A-Za-z0-9][A-Za-z0-9._+-]*$ ]]; then
  echo "version $version is not a release name" >&2
  exit 2
fi

mkdir -p "$out/$version"
out="$(cd "$out" && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export GOTOOLCHAIN="${GOTOOLCHAIN:-$(sed -n 's/^toolchain //p' "$root/go.mod")}"

IFS=, read -r -a arch_list <<<"$arches"
for arch in "${arch_list[@]}"; do
  case "$arch" in
    amd64 | arm64) ;;
    *) echo "unsupported architecture $arch" >&2; exit 2 ;;
  esac
  stage="$work/$arch"
  mkdir -p "$stage"
  # The binaries carry no version, so a release that changes no host code
  # archives the same bytes but VERSION.
  printf '%s\n' "$version" >"$stage/VERSION"
  (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
    -ldflags "-s -w" -o "$stage/lazycloud-agent" ./cmd/agent)
  (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w" \
    -o "$stage/supervisor" ./cmd/supervisor)
  (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w" \
    -o "$stage/lazycloud-traffic" ./cmd/traffic)
  (cd "$root" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -ldflags "-s -w" \
    -o "$stage/lazycloud-snapshotter" ./cmd/snapshotter)
  # The preload library is compiled in the architecture's own image, so an
  # archive for another architecture than this machine's needs Docker to
  # emulate it.
  case "$arch" in
    amd64) geesefs=geesefs manylinux=quay.io/pypa/manylinux2014_x86_64@sha256:f6a6f153c9cf45470507ebbc27013e5db14ce21331b62fd2c540561f25e5f0a5 ;;
    arm64) geesefs=geesefs-arm64 manylinux=quay.io/pypa/manylinux2014_aarch64@sha256:0cc97fd7dd03b7cc3165d195da5740db842514d4759238b9c33bafefd27529f5 ;;
  esac
  mkdir -p "$stage/runtime"
  docker run --rm --platform "linux/$arch" -v "$root/deploy/agent/volume-cache:/src:ro" -v "$stage:/out" "$manylinux" \
    gcc -shared -fPIC -O2 -Wall -Wextra -Werror -fvisibility=hidden -o /out/volume-cache.so /src/volume_cache.c -ldl
  "$root/deploy/local/build-runtime.sh" --arch "$arch" "$stage/runtime" "${pythons[@]}"
  "$root/deploy/local/fetch-geesefs.sh" "$arch"
  cp "$root/bin/$geesefs" "$stage/geesefs"
  archive="$out/$version/lazycloud-agent-linux-$arch.tar.gz"
  tar -C "$stage" --sort=name --owner=0 --group=0 --numeric-owner -czf "$archive.tmp" \
    VERSION lazycloud-agent lazycloud-snapshotter lazycloud-traffic supervisor volume-cache.so runtime geesefs
  mv "$archive.tmp" "$archive"
  echo "$arch $(sha256sum "$archive" | cut -d' ' -f1)"
done

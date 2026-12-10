#!/usr/bin/env bash
# Builds the agent release archives the install script and self-update
# download: <out_dir>/<version>/lazycloud-agent-linux-<arch>.tar.gz, each
# holding VERSION, lazycloud-agent, lazycloud-snapshotter and supervisor at
# its root. The amd64 archive also holds geesefs, volume-cache.so and
# runtime/<python>: arm64 hosts are database pool hosts, which run no
# workload, mount no volume and build no image.
# Prints one "<arch> <sha256>" line per archive.
#
# Usage: deploy/agent/build-bundle.sh [--arch amd64,arm64] [--python "3.12 3.13"] <out_dir> <version>
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
arches=amd64
pythons=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --arch) arches="$2"; shift 2 ;;
    --python) pythons="$2"; shift 2 ;;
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
export GOTOOLCHAIN="${GOTOOLCHAIN:-go1.27.4}"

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
    -o "$stage/lazycloud-snapshotter" ./cmd/snapshotter)
  files=(VERSION lazycloud-agent lazycloud-snapshotter supervisor)
  if [[ "$arch" == amd64 ]]; then
    mkdir -p "$stage/runtime"
    # volume-cache.so is preloaded into workload containers, so it is built
    # against glibc 2.17, the oldest an image may run.
    docker run --rm --platform linux/amd64 -v "$root/deploy/agent/volume-cache:/src:ro" -v "$stage:/out" \
      quay.io/pypa/manylinux2014_x86_64@sha256:f6a6f153c9cf45470507ebbc27013e5db14ce21331b62fd2c540561f25e5f0a5 \
      gcc -shared -fPIC -O2 -Wall -Wextra -Werror -fvisibility=hidden -o /out/volume-cache.so /src/volume_cache.c -ldl
    # shellcheck disable=SC2086 # the Python versions are separate words
    "$root/deploy/local/build-runtime.sh" "$stage/runtime" $pythons
    "$root/deploy/local/fetch-geesefs.sh"
    cp "$root/bin/geesefs" "$stage/geesefs"
    files+=(volume-cache.so runtime geesefs)
  fi
  archive="$out/$version/lazycloud-agent-linux-$arch.tar.gz"
  tar -C "$stage" --sort=name --owner=0 --group=0 --numeric-owner -czf "$archive.tmp" "${files[@]}"
  mv "$archive.tmp" "$archive"
  echo "$arch $(sha256sum "$archive" | cut -d' ' -f1)"
done

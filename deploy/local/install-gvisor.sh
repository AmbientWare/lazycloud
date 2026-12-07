#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
. deploy/host-pins.sh
dest=/usr/local/lib/gvisor/$GVISOR_RELEASE
archive=$(mktemp)
trap 'rm -f "$archive"' EXIT
curl -fsSL -o "$archive" "https://storage.googleapis.com/gvisor/releases/release/$GVISOR_RELEASE/x86_64/gvisor.tar.bz2"
echo "$GVISOR_SHA512_X86_64  $archive" | sha512sum -c -
sudo mkdir -p "$dest"
sudo tar -xjf "$archive" -C "$dest"
sudo "$dest/runsc" install --runtime runsc -- --host-uds=all
sudo "$dest/runsc" install --runtime runsc-docker -- --host-uds=all --net-raw
sudo systemctl restart docker
for runtime in runsc runsc-docker; do
  docker info --format '{{json .Runtimes}}' | grep -q "\"$runtime\""
done

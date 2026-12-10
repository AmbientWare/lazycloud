#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
release=$(mktemp -d)
trap 'rm -rf "$release"' EXIT
go build -o "$release/lazycloud-agent" ./cmd/agent
go build -o "$release/lazycloud-snapshotter" ./cmd/snapshotter
if [ -n "${LAZYCLOUD_OTLP_ENDPOINT:-}" ]; then
  sudo mkdir -p /etc/systemd/system/lazycloud-snapshotter.service.d
  printf '[Service]\nEnvironment=LAZYCLOUD_OTLP_ENDPOINT=%s LAZYCLOUD_OTLP_INSECURE=true\n' "$LAZYCLOUD_OTLP_ENDPOINT" |
    sudo tee /etc/systemd/system/lazycloud-snapshotter.service.d/traces.conf >/dev/null
fi
sudo "$release/lazycloud-agent" install-snapshotter "$@"
docker info --format 'storage driver {{.Driver}}'

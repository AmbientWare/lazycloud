#!/bin/sh
# Usage: deploy/ami/recipe.sh cpu|cpu-arm64|gpu
set -eu
cd "$(dirname "$0")/../.."
echo "#!/bin/bash"
sed '/^#/d' deploy/host-pins.sh
echo "VARIANT=$1"
echo "install_docker() {"
sed '/^#/d' internal/compute/docker.sh
echo "}"
sed 1d deploy/ami/node-setup.sh

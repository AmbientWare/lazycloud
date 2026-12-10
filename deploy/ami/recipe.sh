#!/bin/sh
# Prints the node image recipe of a variant, a script run as root on a fresh
# Amazon Linux 2023 instance: the pins, the variant, the Docker install the
# launcher also runs on a stock image, then node-setup.sh.
#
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

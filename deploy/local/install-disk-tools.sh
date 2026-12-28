#!/bin/sh
# Installs what the disk engine runs, QEMU's tools, nbd-client and the nbd
# module, on a GitHub runner. Node images carry them already.
set -eu
# The runner never reboots, so the initramfs each install would rebuild is
# never read. apt gives maintainer scripts a PATH of its own, so the command
# itself has to go.
sudo dpkg-divert --quiet --local --rename /usr/sbin/update-initramfs
printf '#!/bin/sh\n' | sudo tee /usr/sbin/update-initramfs >/dev/null
sudo chmod 0755 /usr/sbin/update-initramfs
sudo apt-get update -q
sudo apt-get install -y -q qemu-utils qemu-system-common nbd-client
sudo modprobe nbd nbds_max=16 || {
  sudo apt-get install -y -q "linux-modules-extra-$(uname -r)"
  sudo modprobe nbd nbds_max=16
}

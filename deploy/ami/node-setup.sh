#!/bin/bash
# The fleet node image recipe, run as root on a fresh Amazon Linux 2023
# instance of either architecture. deploy/ami/bake.sh prepends
# deploy/host-pins.sh and VARIANT (cpu, cpu-arm64 or gpu) and passes the
# result as user data; it images the instance once the console shows
# LAZYCLOUD_BAKE_OK. The image carries Docker with gVisor's runsc as a
# runtime and lazycloud-snapshotter as its storage driver, FUSE, the disk
# engine's tools, the nbd module and the unit that mounts the disk data
# volume; the agent release, which installs and starts the snapshotter,
# arrives at boot through the launcher's user data. On a database pool host
# the agent then moves Docker to its own storage (cmd/agent/snapshotter.go).
set -Eeuo pipefail

: "${VARIANT:?}" "${DOCKER_VERSION:?}" "${CONTAINERD_VERSION:?}" "${DOCKER_KEY_SHA256:?}" "${GVISOR_RELEASE:?}" "${QEMU_VERSION:?}" "${NBD_VERSION:?}" "${FUSE_CHECK_IMAGE:?}"

# The instance has neither SSH nor an instance profile, so the console is
# the only place its progress shows.
exec > >(tee -a /var/log/lazycloud-bake.log >/dev/console) 2>&1
say() { echo "$*" >/dev/console; }
trap 'say "LAZYCLOUD_BAKE_FAILED line=$LINENO command=$BASH_COMMAND"' ERR

fetch() {
  curl -fsSL --retry 5 -o "$1" "$2"
  echo "$3  $1" | "${4:-sha256sum}" -c -
}

work=$(mktemp -d)
cd "$work"

dnf install -y e2fsprogs amazon-ssm-agent iptables-nft
# Docker's packages are signed by the pinned key and installed at the pinned
# versions, without the build, compose and rootless plugins they recommend.
fetch /etc/pki/rpm-gpg/RPM-GPG-KEY-docker https://download.docker.com/linux/centos/gpg "$DOCKER_KEY_SHA256"
cat >/etc/yum.repos.d/docker-ce.repo <<'REPO'
[docker-ce-stable]
name=Docker CE Stable
baseurl=https://download.docker.com/linux/centos/9/$basearch/stable
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-docker
REPO
dnf install -y --setopt=install_weak_deps=False \
  "docker-ce-$DOCKER_VERSION" "docker-ce-cli-$DOCKER_VERSION" "containerd.io-$CONTAINERD_VERSION"
systemctl enable docker amazon-ssm-agent

# Volume mounters run GeeseFS in containers given /dev/fuse and
# CAP_SYS_ADMIN (internal/agent/volumes.go). A container given the same must
# mount FUSE here. The check runs before Docker's storage moves to the
# snapshotter, which arrives with the agent at boot.
printf 'fuse\n' >/etc/modules-load.d/lazycloud-fuse.conf
modprobe fuse
test -c /dev/fuse
systemctl start docker
[ "$(docker version --format '{{.Server.Version}}')" = "${DOCKER_VERSION%%-*}" ]
docker run --rm --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor=unconfined "$FUSE_CHECK_IMAGE" sh -c \
  'mkdir /m && exec 3<>/dev/fuse && mount -t fuse -o fd=3,rootmode=40000,user_id=0,group_id=0 fuse /m && grep -q " /m fuse " /proc/mounts && umount -l /m'
docker rmi "$FUSE_CHECK_IMAGE"

# qemu-storage-daemon and qemu-img serve and shape disk layers; nbd-client
# attaches them. Built here because Amazon Linux packages neither the daemon
# nor the client; the build tools leave with the sources.
build_deps=(gcc make ninja-build pkgconf-pkg-config glib2-devel zlib-devel python3 python3-tomli bzip2 xz tar flex bison libnl3-devel)
dnf install -y "${build_deps[@]}"
fetch qemu.tar.xz "https://download.qemu.org/qemu-${QEMU_VERSION}.tar.xz" "$QEMU_SHA256"
tar -xJf qemu.tar.xz
(
  cd "qemu-${QEMU_VERSION}"
  ./configure --prefix=/usr/local --target-list= --disable-system --disable-user --disable-docs \
    --disable-werror --enable-tools
  ninja -C build qemu-img storage-daemon/qemu-storage-daemon
  install -m 0755 build/qemu-img build/storage-daemon/qemu-storage-daemon /usr/local/bin/
)
fetch nbd.tar.xz "https://github.com/NetworkBlockDevice/nbd/releases/download/nbd-${NBD_VERSION}/nbd-${NBD_VERSION}.tar.xz" "$NBD_SHA256"
tar -xJf nbd.tar.xz
(
  cd "nbd-${NBD_VERSION}"
  # Its configure refuses --disable-manpages; naming a converter satisfies
  # it, and only the client is built.
  DB2M=true ./configure --prefix=/usr/local --sbindir=/usr/local/sbin
  make -j"$(nproc)" nbd-client
  install -m 0755 nbd-client /usr/local/sbin/nbd-client
)
dnf remove -y gcc ninja-build flex bison glib2-devel zlib-devel libnl3-devel
qemu-storage-daemon --version | sed -n 1p
qemu-img --version | sed -n 1p
nbd-client --version 2>&1 | sed -n 1p || true

# Disks reach containers through kernel NBD devices, loaded at every boot.
printf 'nbd\n' >/etc/modules-load.d/lazycloud-nbd.conf
printf 'options nbd nbds_max=128 max_part=8\n' >/etc/modprobe.d/lazycloud-nbd.conf
modprobe nbd
test -b /dev/nbd127

if [ "$VARIANT" = gpu ]; then
  # The driver first: the container toolkit configures a Docker runtime that
  # cannot work without it.
  dnf install -y dnf-plugins-core
  dnf config-manager --add-repo https://developer.download.nvidia.com/compute/cuda/repos/amzn2023/x86_64/cuda-amzn2023.repo
  dnf module enable -y "nvidia-driver:${NVIDIA_DRIVER_STREAM}"
  dnf install -y "nvidia-open-3:${NVIDIA_DRIVER_VERSION}-${NVIDIA_DRIVER_RELEASE}"
  curl -fsSL -o /etc/yum.repos.d/nvidia-container-toolkit.repo \
    https://nvidia.github.io/libnvidia-container/stable/rpm/nvidia-container-toolkit.repo
  dnf install -y nvidia-container-toolkit
  nvidia-ctk runtime configure --runtime=docker
  nvidia-smi -L
fi

# gVisor runs every workload container. The agent serves and dials Unix
# sockets inside bind mounts, so sandboxes need host UDS access both ways;
# GPU sandboxes proxy the driver.
arch=$(uname -m)
case "$arch" in
  x86_64) gvisor_sha512=$GVISOR_SHA512_X86_64 ;;
  aarch64) gvisor_sha512=$GVISOR_SHA512_AARCH64 ;;
esac
fetch gvisor.tar.bz2 "https://storage.googleapis.com/gvisor/releases/release/${GVISOR_RELEASE}/${arch}/gvisor.tar.bz2" \
  "$gvisor_sha512" sha512sum
dest=/usr/local/lib/gvisor/$GVISOR_RELEASE
mkdir -p "$dest"
tar -xjf gvisor.tar.bz2 -C "$dest"
ln -sf "$dest/runsc" /usr/local/bin/runsc
ln -sf "$dest/containerd-shim-runsc-v1" /usr/local/bin/containerd-shim-runsc-v1
runsc --version | sed -n 1p
runsc_args='["--host-uds=all"]'
if [ "$VARIANT" = gpu ]; then
  driver=$(nvidia-smi --query-gpu=driver_version --format=csv,noheader | sed -n 1p | tr -d '[:space:]')
  if ! runsc nvproxy list-supported-drivers | grep -qx "$driver"; then
    echo "driver $driver is not an ABI gVisor $GVISOR_RELEASE proxies" >&2
    exit 1
  fi
  runsc_args='["--host-uds=all", "--nvproxy"]'
fi
# Hosts offer containers every core. Docker starts every container in
# lazycloud-workloads.slice, which system.slice (the agent, Docker,
# containerd) outweighs tenfold for CPU, so busy containers cannot starve
# heartbeats. runsc puts the sandbox and gofer in the container's cgroup;
# only the shim and runsc's own commands run in system.slice.
printf '[Unit]\nDescription=LazyCloud workload containers\n\n[Slice]\nCPUWeight=100\n' \
  >/etc/systemd/system/lazycloud-workloads.slice
mkdir -p /etc/systemd/system/system.slice.d
printf '[Slice]\nCPUWeight=1000\n' >/etc/systemd/system/system.slice.d/lazycloud.conf
systemctl daemon-reload
daemon=/etc/docker/daemon.json
[ -s "$daemon" ] || echo '{}' >"$daemon"
python3 - "$daemon" "$dest/runsc" "$runsc_args" <<'PY'
import json, sys
path, runsc, args = sys.argv[1], sys.argv[2], json.loads(sys.argv[3])
with open(path) as f:
    config = json.load(f)
config.setdefault("runtimes", {})["runsc"] = {"path": runsc, "runtimeArgs": args}
# A Docker daemon in a container sets netfilter rules, which the sandbox
# accepts only over raw sockets.
config["runtimes"]["runsc-docker"] = {"path": runsc, "runtimeArgs": args + ["--net-raw"]}
config["cgroup-parent"] = "lazycloud-workloads.slice"
# Images are read lazily through lazycloud-snapshotter, which the agent
# installs from its release at boot (cmd/agent/snapshotter.go, which sets
# the same keys and leaves Docker running when they are already set).
# Docker keeps images in containerd, on the snapshotter, and keeps
# containers running across its own restarts.
config.setdefault("features", {})["containerd-snapshotter"] = True
config["storage-driver"] = "lazycloud"
config["live-restore"] = True
with open(path, "w") as f:
    json.dump(config, f, indent=4)
    f.write("\n")
PY
cat >>/etc/containerd/config.toml <<'TOML'

[proxy_plugins.lazycloud]
  type = "snapshot"
  address = "/run/lazycloud-snapshotter/snapshotter.sock"
  [proxy_plugins.lazycloud.exports]
    root = "/var/lib/lazycloud-snapshotter"
TOML
systemctl restart containerd docker
docker info --format '{{json .Runtimes}}' | grep -q '"runsc"'
docker info --format '{{json .Runtimes}}' | grep -q '"runsc-docker"'
docker info --format '{{.Driver}}' | grep -qx lazycloud
systemctl show -p CPUWeight system.slice | grep -qx 'CPUWeight=1000'

# The snapshotter's frame cache and disks' unpublished writes share a data
# volume, mounted at hostproto.DataRoot before the snapshotter and the
# agent start: the EBS volume the launcher maps at /dev/sdf
# (internal/compute/launcher.go), or on a type with NVMe instance store, its
# first instance store volume. Instance store is empty after every stop, so
# a volume without a filesystem is formatted.
cat >/usr/local/sbin/lazycloud-data-volume <<'SCRIPT'
#!/bin/bash
set -euo pipefail
target=/var/lib/lazycloud-data
mountpoint -q "$target" && exit 0
device=""
for _ in $(seq 120); do
  if [ -e /dev/sdf ]; then
    device=$(readlink -f /dev/sdf)
    break
  fi
  device=$(lsblk -dnpo NAME,MODEL | awk '/Amazon EC2 NVMe Instance Storage$/ { print $1; exit }')
  [ -n "$device" ] && break
  sleep 0.5
done
if [ -z "$device" ]; then
  echo "no disk data volume: neither /dev/sdf nor an instance store volume appeared" >&2
  exit 1
fi
blkid -p "$device" >/dev/null || mkfs.ext4 -q -E nodiscard -L lazycloud-data "$device"
mkdir -p "$target"
mount -o noatime "$device" "$target"
chmod 0700 "$target"
SCRIPT
chmod 0755 /usr/local/sbin/lazycloud-data-volume
cat >/etc/systemd/system/lazycloud-data-volume.service <<'UNIT'
[Unit]
Description=LazyCloud data volume

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/local/sbin/lazycloud-data-volume

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable lazycloud-data-volume.service

# The bake instance has a data volume of each variant's kind.
systemctl start lazycloud-data-volume.service
mountpoint -q /var/lib/lazycloud-data
umount /var/lib/lazycloud-data
systemctl stop lazycloud-data-volume.service

# The agent's unit (written by its install-service) runs workloads under
# runsc on these hosts and starts once the data volume is mounted, as does
# the snapshotter's (written by install-snapshotter).
mkdir -p /etc/systemd/system/lazycloud-agent.service.d /etc/systemd/system/lazycloud-snapshotter.service.d
printf '[Unit]\nRequires=lazycloud-data-volume.service\nAfter=lazycloud-data-volume.service\n\n[Service]\nEnvironment=LAZYCLOUD_OCI_RUNTIME=runsc\n' \
  >/etc/systemd/system/lazycloud-agent.service.d/node-image.conf
printf '[Unit]\nRequires=lazycloud-data-volume.service\nAfter=lazycloud-data-volume.service\n' \
  >/etc/systemd/system/lazycloud-snapshotter.service.d/node-image.conf

# A reserve launched able to hibernate writes its memory to a swap file on
# the root volume. hibinit-agent creates the file at each cold boot and puts
# resume=PARTUUID=... resume_offset=... on the boot entry, so the initrd
# finds the root partition whatever order the disks probe in; a release that
# named it by device would resume from whichever disk came first, so the
# bake refuses one. acpid hands EC2's hibernate request to it. The kernel
# keeps its default image size: a smaller image swaps out dockerd and
# containerd, and the first container after a resume then pages them back
# from EBS for seconds.
dnf install -y ec2-hibinit-agent acpid
grep -q PARTUUID /usr/bin/hibinit-agent
systemctl enable hibinit-agent.service acpid.service

# Every boot pays for every boot service.
systemctl mask update-motd.service update-motd.timer systemd-boot-update.service

cat >/etc/lazycloud-node-image.json <<MARKER
{"variant":"$VARIANT","docker":"$DOCKER_VERSION","containerd":"$CONTAINERD_VERSION","gvisor":"$GVISOR_RELEASE","qemu":"$QEMU_VERSION","nbd":"$NBD_VERSION","runtimes":["runsc","runsc-docker"]}
MARKER
cd /
rm -rf "$work"
dnf clean all
sync
say "LAZYCLOUD_BAKE_OK variant=$VARIANT"

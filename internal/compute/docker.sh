# shellcheck shell=sh
# Installs Docker Engine and containerd on Amazon Linux 2023, as root, from
# Docker's Enterprise Linux 9 packages: Amazon Linux packages an older
# Docker. The packages are verified against the key whose file has
# DOCKER_KEY_SHA256 and installed at these versions, without the build,
# compose and rootless plugins they recommend. The node image recipe
# (deploy/ami/recipe.sh) and the launcher's user data both run these lines.
DOCKER_VERSION=29.10.1-1.el9
CONTAINERD_VERSION=2.4.2-4.el9
DOCKER_KEY_SHA256=e6c650e0700b1bf4868b693b30761b926844befc8a0acb7ac0dd9b1faf1b7423
curl -fsSL --retry 5 -o /etc/pki/rpm-gpg/RPM-GPG-KEY-docker https://download.docker.com/linux/centos/gpg
echo "$DOCKER_KEY_SHA256  /etc/pki/rpm-gpg/RPM-GPG-KEY-docker" | sha256sum -c -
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

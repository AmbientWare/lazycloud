#!/bin/sh
# Runs the tests CI runs on runners set up as hosts (the agent owner tests,
# the disk engine's root tests and acceptance) in a Lima VM built like the
# local stack's host (lima.sh), with the Go toolchain go.mod pins and the
# snapshotter installed by the script CI runs. The VM mounts this machine's
# main checkout, worktrees included, read-write at the same path, and
# reaches the compose test stack on this machine through forwards, so
# `docker compose -f compose.test.yaml up -d --wait` serves it too.
#
# Usage: deploy/local/test-vm.sh changed|all|up|test|acceptance|host-runtime|role|down|reset
#   changed           the parts of all that this branch's changes reach
#   all               every host test, in three VMs side by side: acceptance
#                     in this one, the agent's in lazycloud-test-agent, the
#                     rest in lazycloud-test-host. It creates or starts them,
#                     keeps each part's output in .lazycloud/test-logs,
#                     prints how each ended and stops its VM, whose memory
#                     is this machine's /dev/shm. The other commands take
#                     one of them from LAZYCLOUD_VM_NAME
#   up                download Lima and the image into the main checkout's
#                     .lazycloud/, create or start the VM, set it up once,
#                     mark it a host-test machine and install this tree's
#                     snapshotter while no container runs
#   test ARGS         go test ARGS as root in this tree
#   acceptance ARGS   acceptance.sh prepare here, then acceptance.sh run
#                     ARGS as root in the VM
#   host-runtime PART host-runtime.sh agent, host or database as root, the
#                     last after role database
#   role ROLE         set the idle VM's Docker up as a database pool host's
#                     (database), whose tests need it, or as any other
#                     host's (general)
#   down              stop the VM
#   reset             delete the VM
#
# A new VM has the cores and memory of CI's runner; LAZYCLOUD_VM_CPUS and
# LAZYCLOUD_VM_MEMORY change them.
#
# test, acceptance and host-runtime pass on this shell's LAZYCLOUD_TEST_*
# settings and exit with go test's status. The agent suite and acceptance
# reset the VM before their first test, so one VM runs one at a time.
set -eu
cd "$(dirname "$0")/../.."
tree=$PWD
checkout=$(dirname "$(git rev-parse --path-format=absolute --git-common-dir)")
case $tree in
  "$checkout" | "$checkout"/*) ;;
  *) echo "the test VM mounts $checkout, which does not hold $tree" >&2; exit 1 ;;
esac
state=$checkout/.lazycloud
vm=${LAZYCLOUD_VM_NAME:-lazycloud-test}
host_test_marker=/etc/lazycloud-host-test
# shellcheck source=deploy/local/lima.sh
. deploy/local/lima.sh

# The image's kernel has no 9p, so the checkout is shared over virtiofs.
# Lima finds virtiofsd through the vhost-user directory beside the QEMU it
# runs and starts it without a sandbox option; the namespace sandbox it
# then defaults to needs user namespaces this machine may refuse, so a
# wrapper runs it without one.
VIRTIOFSD_VERSION=1.14.0
VIRTIOFSD_SHA256=2e4fe9571f492b00baa34bc4e708e950039c5da05b830b31a8d179cb6ac8978e
virtiofsd=$state/virtiofsd-$VIRTIOFSD_VERSION
export QEMU_SYSTEM_X86_64="$virtiofsd/bin/qemu-system-x86_64"

install_virtiofsd() {
  [ -x "$virtiofsd/bin/virtiofsd" ] && return 0
  fetch "$state/virtiofsd.zip" "https://gitlab.com/-/project/21523468/uploads/f505704014ae7a816e515f2a05a93d8b/virtiofsd-v$VIRTIOFSD_VERSION.zip" "$VIRTIOFSD_SHA256"
  mkdir -p "$virtiofsd/bin" "$virtiofsd/share/qemu/vhost-user"
  unzip -p "$state/virtiofsd.zip" target/x86_64-unknown-linux-musl/release/virtiofsd >"$virtiofsd/virtiofsd"
  chmod 0755 "$virtiofsd/virtiofsd"
  rm "$state/virtiofsd.zip"
  ln -sf "$(command -v qemu-system-x86_64)" "$QEMU_SYSTEM_X86_64"
  printf '{"type": "fs", "binary": "%s"}\n' "$virtiofsd/bin/virtiofsd" >"$virtiofsd/share/qemu/vhost-user/50-virtiofsd.json"
  printf '#!/bin/sh\nexec "%s" --sandbox none "$@"\n' "$virtiofsd/virtiofsd" >"$virtiofsd/bin/virtiofsd"
  chmod 0755 "$virtiofsd/bin/virtiofsd"
}

BUILDX_VERSION=0.39.1
BUILDX_SHA256=903090816da68f8bc1a2ff5346dd163a5adacfce4548d003c75df42cd47a9bf4
buildx_plugin=/usr/local/lib/docker/cli-plugins/docker-buildx

install_buildx() {
  shell sh -c "echo '$BUILDX_SHA256  $buildx_plugin' | sha256sum -c --status - 2>/dev/null" && return 0
  fetch "$state/docker-buildx" "https://github.com/docker/buildx/releases/download/v$BUILDX_VERSION/buildx-v$BUILDX_VERSION.linux-amd64" "$BUILDX_SHA256"
  shell install -D -m 0755 "$state/docker-buildx" "$buildx_plugin"
  rm "$state/docker-buildx"
}

# mount_checkout mounts the checkout. The image's cloud-init skips mounts
# named by tag, as Lima names them, so this adds Lima's to fstab once.
mount_checkout() {
  shell mountpoint -q "$checkout" && return 0
  shell sh -c "grep -q ' virtiofs ' /etc/fstab ||
    sed -n 's/^- \[\(lima-[^,]*\), \([^,]*\), virtiofs, \"\([^\"]*\)\".*/\1 \2 virtiofs \3 0 0/p' /mnt/lima-cidata/user-data >>/etc/fstab"
  shell mkdir -p "$checkout"
  shell mount "$checkout"
}

setup() {
  # The virtiofs share stops answering for good when its interrupt moves to
  # another CPU, which irqbalance does under load.
  shell systemctl mask --now irqbalance
  mount_checkout
  node_image
  shell touch "$host_test_marker"
  # The node recipe removes the compiler, which -race needs, and the disk
  # engine's tests write through qemu-io, which the node recipe does not
  # build.
  shell sh -c "command -v gcc >/dev/null && command -v qemu-io >/dev/null ||
    dnf install -y -q gcc qemu-img"
  install_buildx
  go=$(sed -n 's/^toolchain //p' go.mod)
  if [ "$(shell sh -c 'head -1 /usr/local/go/VERSION 2>/dev/null' || true)" != "$go" ]; then
    archive=$go.linux-amd64.tar.gz
    shell sh -c "cd /tmp && curl -fsSLO https://dl.google.com/go/$archive &&
      echo \"\$(curl -fsSL https://dl.google.com/go/$archive.sha256)  $archive\" | sha256sum -c - &&
      rm -rf /usr/local/go && tar -xzf $archive -C /usr/local && rm $archive"
  fi
  # shellcheck disable=SC2046 # one word per port
  forward $(sed -n 's/.*"127\.0\.0\.1:\([0-9]*\):.*/\1/p' compose.test.yaml)
  # A running snapshotter keeps its version, so this tree's replaces it
  # only on an idle VM.
  if [ -z "$(shell docker ps --quiet)" ]; then shell systemctl stop lazycloud-snapshotter 2>/dev/null || true; fi
  run deploy/local/install-snapshotter.sh
}

# run runs a command as root in this tree with the tools hosts and CI
# runners have on PATH. Binaries the tests build skip VCS stamping, which
# would read the checkout's git index across the mount. The VM's /tmp is
# memory, which has no extended attributes on its kernel; image builds need
# them, so the tests keep their hosts' files on disk, as hosts do. A run
# ends by removing the volumes no container uses and giving the space back to
# this machine, whose disk files hold it.
run() {
  for name in $(env | sed -n 's/^\(LAZYCLOUD_TEST_[A-Z0-9_]*\)=.*/\1/p'); do
    eval "set -- \"\$name=\${$name}\" \"\$@\""
  done
  "$limactl" shell --workdir "$tree" "$vm" sudo env \
    PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin GOFLAGS=-buildvcs=false TMPDIR=/var/tmp "$@" && ended=0 || ended=$?
  shell sh -c "docker volume prune -f >/dev/null; fstrim -a" || true
  return "$ended"
}

ready() {
  [ "$("$limactl" list --format '{{.Status}}' "$vm" 2>/dev/null)" = Running ] && return 0
  echo "the test VM is not running; deploy/local/test-vm.sh up starts it" >&2
  exit 1
}

part() { # name vm memory command...
  name=$1 part_vm=$2 memory=$3
  shift 3
  (
    export LAZYCLOUD_VM_NAME="$part_vm" LAZYCLOUD_VM_MEMORY="${LAZYCLOUD_VM_MEMORY:-$memory}"
    begun=$(date +%s)
    status=passed
    for command in up "$@"; do
      # shellcheck disable=SC2086 # a command and its argument
      deploy/local/test-vm.sh $command || { status="FAILED in $command"; break; }
    done >"$logs/$name.log" 2>&1
    deploy/local/test-vm.sh down >>"$logs/$name.log" 2>&1 || true
    echo "$name: $status after $(($(date +%s) - begun))s, $logs/$name.log" | tee "$logs/$name.result"
    grep -E '^ *--- FAIL|^panic' "$logs/$name.log" || true
  ) &
}

reach_of() {
  base=$(git merge-base HEAD origin/main)
  files=$( { git diff --name-only "$base"; git ls-files --others --exclude-standard; } |
    grep -vE '\.mdx?$|^(docs|web)/' || true)
  touched() { echo "$files" | grep -qE "$1"; }
  if touched '^(go\.mod|go\.sum|deploy/(local|agent|images|host-pins)|compose\.test)'; then echo agent host acceptance; return; fi
  if touched '^(cmd/(supervisor|traffic)|internal/(agent|diskengine|hostproto|imagefs|runnerproto|runtimes|serverlink|supervisor|traffic)|contracts/(host|runner))'; then echo agent; fi
  if touched '^(cmd/(agent|snapshotter|supervisor|traffic)|internal/(agent|databases|diskengine|hostproto|imagefs|serverlink|supervisor|traffic)|contracts/(host|imagefs))'; then echo host; fi
  if touched '^(cmd|internal|acceptance|migrations|contracts)/'; then echo acceptance
  elif touched '^(python|go|conformance)/|^(pyproject\.toml|uv\.lock)$'; then echo sdks; fi
}

case "${1:-}" in
  all | changed)
    parts="agent host acceptance"
    if [ "$1" = changed ]; then parts=$(reach_of); fi
    if [ -z "$parts" ]; then echo "no host test reaches this branch's changes"; exit 0; fi
    logs=$state/test-logs
    rm -rf "$logs"
    mkdir -p "$logs"
    install_virtiofsd
    install_lima
    deploy/local/fetch-geesefs.sh
    started=0
    for each in $parts; do
      started=$((started + 1))
      case $each in
        acceptance) part acceptance lazycloud-test 16GiB acceptance ;;
        sdks) part sdks lazycloud-test 16GiB "acceptance -run ^Test(EveryLanguage|TheCLI)" ;;
        agent) part agent lazycloud-test-agent 8GiB "host-runtime agent" ;;
        host) part host lazycloud-test-host 8GiB "role general" "host-runtime host" "role database" "host-runtime database" ;;
      esac
    done
    wait
    [ "$(cat "$logs"/*.result | grep -c ': passed ')" = "$started" ]
    ;;
  up)
    install_virtiofsd
    start 4 16GiB "mounts:
  - location: \"$checkout\"
    writable: true
mountType: virtiofs"
    setup
    ;;
  test)
    shift
    ready
    shell touch "$host_test_marker"
    run go test "$@"
    ;;
  acceptance)
    shift
    ready
    shell touch "$host_test_marker"
    # The VM starts the CLI from this tree's virtual environment, so the
    # Python it links to has to be on the mount too.
    UV_PYTHON_INSTALL_DIR="$state/python" UV_PYTHON_PREFERENCE=only-managed deploy/local/acceptance.sh prepare
    run deploy/local/acceptance.sh run "$@"
    ;;
  host-runtime)
    shift
    ready
    shell touch "$host_test_marker"
    deploy/local/fetch-geesefs.sh
    run deploy/local/host-runtime.sh "$@"
    ;;
  role)
    ready
    case "${2:-}" in
      database) flag=--database-host ;;
      general) flag= ;;
      *) echo "usage: $0 role database|general" >&2; exit 2 ;;
    esac
    if [ -n "$(shell docker ps --quiet)" ]; then
      echo "the test VM runs containers; its Docker changes role only while idle" >&2
      exit 1
    fi
    shell systemctl stop lazycloud-snapshotter 2>/dev/null || true
    run deploy/local/install-snapshotter.sh ${flag:+"$flag"}
    ;;
  down) stop_vm ;;
  reset) delete_vm ;;
  *) echo "usage: $0 changed|all|up|test|acceptance|host-runtime|role|down|reset" >&2; exit 2 ;;
esac

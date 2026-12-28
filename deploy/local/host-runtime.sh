#!/bin/bash
# The host runtime's own tests as CI's host-runtime job runs them, as root on
# a machine set up as a host (install-snapshotter.sh, install-gvisor.sh and
# the disk engine's tools) with the compose object store up. They are the
# tests in files that carry the hostruntime tag; the rest of each package
# needs no host and runs with go test ./....
#
# Usage: deploy/local/host-runtime.sh agent|host|database
#   agent     the agent's suite, and what gVisor changes once more under it
#   host      the image, supervisor and disk engine suites
#   database  the suites that need a database pool host's Docker
#             (install-snapshotter.sh --database-host)
#
# A test that every run here skipped fails the job, but for the one about
# hosts that cannot checkpoint: this one's gVisor can.
set -euo pipefail
cd "$(dirname "$0")/../.."

database='TestBlockVolumeIsFormatted|TestAnExitedContainerWhoseBlockVolume|TestAStoppedContainerReleasesItsBlockVolume|TestADatabaseHostsContainers|TestADatabaseContainersRoot'
gvisor='TestAContainerSendsOnlyFromItsOwnAddress|TestADockerPod|TestAnAdoptedContainer|TestNetworkPolicy|TestAContainerWithADockerDaemon|TestContainersOnOneHostExchangeNoFrame|TestWhatAContainerSendsThePlatformsStorage|TestSnapshotUnderRunscRestoresARunningPod|TestASnapshotRestoresIntoTheMountsItsContainerHad|TestPodNamesReachAContainerRestoredFromACheckpoint|TestASandboxKeepsNoMountTheHostUnmountsWhileItRuns'
log=$(mktemp)
trap 'rm -f "$log"' EXIT

# suite PACKAGES [go test flags]
suite() {
  local packages tests
  read -r -a packages <<<"$1"
  shift
  tests=$(for package in "${packages[@]}"; do
    grep -l '^//go:build hostruntime$' "$package"/*_test.go
  done | xargs sed -n 's/^func \(Test[A-Za-z0-9_]*\)(.*/\1/p' | paste -sd'|')
  sudo --preserve-env=HOME,GOPATH,GOCACHE,GOMODCACHE,GOTOOLCHAIN,LAZYCLOUD_TEST_OCI_RUNTIME env PATH="$PATH" \
    go test -tags hostruntime -run "^($tests)\$" -v "${packages[@]}" "$@" 2>&1 | tee -a "$log"
}

case "${1:-}" in
  agent)
    deploy/local/fetch-geesefs.sh
    suite ./internal/agent -race -skip "$database"
    LAZYCLOUD_TEST_OCI_RUNTIME=runsc suite ./internal/agent -race -run "$gvisor"
    ;;
  host)
    deploy/local/fetch-geesefs.sh
    # It converts every layer of a real image, which the race detector makes
    # several times slower.
    suite ./internal/imagefs
    suite ./internal/imagefs/snapshotter -race
    suite ./cmd/agent -race
    suite ./internal/supervisor -race
    suite ./internal/diskengine -race
    ;;
  database)
    suite ./internal/agent -race -run "$database"
    suite ./internal/databases
    ;;
  *) echo "usage: $0 agent|host|database" >&2; exit 2 ;;
esac

results() { sed -n "s/^ *--- $1: \\([^ ]*\\) .*/\\1/p" "$log" | sort -u; }
if skipped=$(comm -23 <(results SKIP) <(results PASS) |
  grep -vx TestAHostThatReportsNoCheckpointingFailsASnapshotAndKeepsThePodServing); then
  echo "no run here ran these tests:" >&2
  echo "$skipped" >&2
  exit 1
fi

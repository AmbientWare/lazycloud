# Local stack

`deploy/local/run.sh start` starts the services below, builds the binaries
and the agent release with the managed Python runtime, migrates, and creates
the `dev` user, workspace and token. The server and scheduler run on this
machine and the agent runs on the host VM. It prints the SDK environment to
export; `deploy/local/run.sh stop` ends them and stops the VM. State, logs
and credentials live in `.lazycloud/`.

## Host VM

Workloads run in a Lima VM that `deploy/local/host-vm.sh` builds from Amazon
Linux 2023 with the node image recipe (`deploy/ami/recipe.sh`), so it
runs the same Docker, gVisor and lazycloud-snapshotter as fleet hosts, with
an extra disk as the data volume fleet hosts keep their frame cache and disks
on. This machine's Docker stays as it is. The script needs KVM (the `kvm`
group) and `qemu-system-x86_64`, not root.

- `up` creates or starts the VM and installs the current agent release the
  way hosts join. The first one downloads Lima and the image into
  `.lazycloud/` and takes several minutes.
- `down` stops the VM; `reset` deletes it.
- The agent replaces the VM's snapshotter with its release's when it starts
  while no container runs there; otherwise `reset` gives a fresh host.
- Lima's socket paths must stay short. In a deep checkout, point
  `LAZYCLOUD_LIMA_HOME` at a short directory.

The VM reaches the server, registry and Garage through forwards to Lima's
host address. Presigned URLs name the Docker bridge address, which the VM
answers too.

With that environment exported, `lazycloud deploy` and the SDK work against
the stack, and `lazycloud machine join m1 --workspace dev` enrolls
another machine from the agent release run.sh published. A join runs as root
and switches that machine's Docker to the snapshotter, restarting it
(docs/platform/compute.mdx says how to revert), so the VM is the easier host.
The Python tests that need a running platform read `LAZYCLOUD_TEST_ENDPOINT`,
`LAZYCLOUD_TEST_TOKEN` and `LAZYCLOUD_TEST_WORKSPACE`, which run.sh prints on
its second export line, and skip without them:
`uv run --group dev pytest -x -s python/tests/acceptance python/lazycloud/tests/test_*_live.py`.
`TestTheCLIAndItsShellsWorkAgainstThePlatform` in `acceptance/` runs them in CI.

The browser specs that need a running platform (`web/tests/e2e/stack.spec.ts`
and `confirmations.spec.ts`) skip unless `WEB_E2E_STACK=1`. They sign in
with `WEB_E2E_SESSION` from `bin/server admin create-session --email
dev@lazycloud.local`, call the API with `WEB_E2E_TOKEN` and work in
`WEB_E2E_WORKSPACE=dev`. The server accepts dashboard requests only from
`LAZYCLOUD_PUBLIC_URL`, so start it with `http://127.0.0.1:4175`, the
origin Playwright serves the dashboard on, then run `bun run test:e2e` in
`web/`.

## Test VM

`deploy/local/test-vm.sh` runs the tests CI runs on runners set up as
hosts: the agent owner tests, the disk engine's root tests and acceptance.
Its VM, `lazycloud-test`, is built like the host VM, adds the Go toolchain
go.mod pins and the buildx plugin acceptance builds with, and installs the
snapshotter with CI's script. It mounts the
main checkout, worktrees included, at the same path, so edits need no copy,
and reaches the compose test stack on this machine, which must be up.

- `changed` runs the host tests this branch's changes reach. A change to
  the CLI or an SDK runs only the tests that use them, in about two minutes.
- `all` runs every host test, in three VMs side by side, in about seven
  minutes. The first run creates the other two, `lazycloud-test-agent` and
  `lazycloud-test-host`. The three hold up to 32 GiB of memory; a command
  below runs in one of them when `LAZYCLOUD_VM_NAME` names it.
- `up` creates or starts the VM, marks it a host-test machine and installs
  this tree's snapshotter while no container runs there. The first takes
  about three minutes after a one-time 1.8 GB image download; later ones
  take seconds.
- `test ARGS` runs `go test ARGS` as root in this tree, for example
  `test -race -tags hostruntime -run TestVolumes ./internal/agent`. Each
  test image is converted the first time a test uses it.
- `acceptance ARGS` runs `deploy/local/acceptance.sh`, as CI's acceptance
  job does, with ARGS added to its `go test`.
- `role database` sets the idle VM's Docker up as a database pool host's,
  with containers in user namespaces, which the database host tests need
  and other hosts' tests do not expect; `role general` sets it back.
- `down` stops the VM; `reset` deletes it.

The agent suite (`./internal/agent` with the `hostruntime` tag) and
acceptance each take the machine before their first test:

- They run only on a machine that has `/etc/lazycloud-host-test`. `up`,
  `test` and `acceptance` create it in the VM and CI's host jobs on their
  runners. Anywhere else the suite fails with one line that says so and
  changes nothing; `sudo touch /etc/lazycloud-host-test` marks a machine
  whose images and build cache may be deleted.
- They need `bin/geesefs`. Without it the whole agent suite fails before its
  first test; `deploy/local/fetch-geesefs.sh` fetches it, and `acceptance`
  does so itself.
- One suite runs at a time. A suite locks the marker until its process
  ends, and a second one started meanwhile fails at once.
- The suite then resets the machine: it removes the containers the suites
  started, the build cache, every lazily pulled layer and every image no
  container uses, and restarts the snapshotter, so a run gets nothing from
  the one before it. Other containers and their images stay. If one of them
  runs on a lazily pulled layer, the suite names it and fails before it
  deletes anything else.

## Services

`docker compose up -d --wait postgres object-store` starts PostgreSQL on
127.0.0.1:25432 and Garage's S3 API on 127.0.0.1:23900 and on the Docker
bridge gateway (`LAZYCLOUD_DOCKER_BRIDGE_IP`, 172.17.0.1 by default). The
platform presigns URLs for the gateway address. A workload container reaches
no port of its host, so the host's traffic program carries its connections to that
address and port.
`docker compose run --rm object-store-bootstrap` creates the `lazycloud` and
`lazycloud-layers` buckets and the development key. Both steps are idempotent.
run.sh also starts the image registry on 127.0.0.1:25000 and Jaeger.

Tests use `docker compose -f compose.test.yaml up -d --wait`, a disposable
PostgreSQL on 127.0.0.1:15442 and Garage on 127.0.0.1:15900 (admin API on
15903), never this stack. Each test makes its own buckets there and deletes
them when it ends.

The server, scheduler and agent serve Prometheus metrics at `/metrics` on
`LAZYCLOUD_METRICS_ADDR` when it is set. Each binary exports traces over
OTLP/gRPC to `LAZYCLOUD_OTLP_ENDPOINT` (`LAZYCLOUD_OTLP_INSECURE=true` for a
local collector). Both are off by default. `LAZYCLOUD_LOG_FORMAT` picks `text` or `json` logs.

run.sh sends traces to the `jaeger` service at http://127.0.0.1:16686; the VM's
agent, traffic program and snapshotter send theirs through the server, as fleet hosts do.

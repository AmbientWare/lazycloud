# Production deployment

Terraform builds the infrastructure (deploy/terraform), Ship publishes a
version, Deploy records it on the `prod` branch, and Argo CD syncs the chart
(`deploy/helm/lazycloud`) from that branch into namespace `lazycloud-prod`.

## Ship and roll back

| Command | What it does |
| --- | --- |
| `gh workflow run ship.yml -f bump=patch` (or `minor`, `major`) | Tags the next version on main, pushes the server, scheduler and web images and the Python bases, publishes the CLI to PyPI and `go/`, `examples/` and `connector/` to their public repositories, and calls Deploy |
| `gh workflow run deploy.yml -f version=<x.y.z>` | Writes `prod` as that version's tree plus `values-deployment.yaml`; an earlier version rolls back. Migrations do not roll back. The run ends when the API serves that version, or fails after 15 minutes |
| `gh workflow run node-images.yml` | Bakes the CPU (amd64 and arm64) and GPU node images into every fleet region; its summary holds the `LAZYCLOUD_FLEET_IMAGES` value for the env file |

The scheduler needs the same registry settings as the server to remove deleted images. Apply the shared registry values in `platform-deployment` before rolling out the scheduler.

A sync migrates first, then replaces the server and scheduler. Once every
server pod runs the version, the `publish-agent-release` hook makes its agent
release the one hosts install and update to. A new server therefore meets the
previous release's agents until they update, and a host protocol change keeps
working with them.

Publication does not wait for a canary host. A server serves only its own
agent archive and the scheduler launches nothing until that release is the
target, so no host could launch on the previous release while a canary
proved this one. Hosts that update try the release and roll back when it
opens no session. After Ship, check that the first new host of each image
kind on the release reaches ready.

Some releases need a step before Ship. New scheduler IAM applies
`platform-deployment` first; it only adds permissions. A release
that changes what Ship may push to or read applies `github` first, before the
merge when the docs already tell readers to install from it: the docs site
publishes main at once. A new release repository applies `platform-core`,
`github` and `platform-deployment` first. A change to `deploy/ami`, `deploy/host-pins.sh` or
`internal/compute/docker.sh` runs Node images from main and lands a PR updating `LAZYCLOUD_FLEET_IMAGES`. A host on an
image without the `runsc-docker` runtime refuses `docker_enabled` containers
and says so in its preflight checks. The agent's installer puts Docker in
experimental mode, which memory snapshots need, on every host; the node image
sets it ahead so a fleet host's boot does not restart Docker. Database volumes
and snapshots use the fleet account's default EBS key. A customer managed default key carries the tag
`lazycloud:fleet` with the fleet name, or the scheduler cannot use it.

## Settings and secrets

"Values" is platform-deployment's `values.json`, which Deploy merges into the
chart. "Env file" is `deploy/helm/lazycloud/environments/prod.yaml`. The
platform document is Secrets Manager `lazycloud-prod/platform`, which
Terraform writes; the operator document is `lazycloud-prod/operator`, which
the operator writes and Terraform only reads. All variables carry the
`LAZYCLOUD_` prefix.

| Setting | From | Read by |
| --- | --- | --- |
| `DATABASE_URL`, `DATABASE_SESSION_URL` | platform document | server, scheduler, migrate (publish-agent-release reads the first) |
| `SECRETS_MASTER_KEY` | platform document, as file `secrets.key` (`SECRETS_KEY_FILE`) | server, scheduler |
| `STRIPE_WEBHOOK_SECRET` | platform document | server |
| `CLOUDFLARE_TUNNEL_CREDENTIALS` | platform document, as file `credentials.json` | cloudflared |
| `WORKOS_CLIENT_ID`, `WORKOS_API_KEY` | operator document | server |
| `STRIPE_API_KEY` | operator document | server, scheduler |
| `RESEND_WEBHOOK_SECRET` | operator document | server |
| `RESEND_API_KEY` | operator document | scheduler |
| `CLOUDFLARE_API_TOKEN` (custom domains) | operator document | server |
| `TCP_DNS_API_TOKEN` (DNS edit on the zone) | operator document | cert-manager |
| Listen addresses, `PUBLIC_URL`, `EDGE_URL`, `EDGE_TCP_URL`, `EDGE_TCP_CERT`/`_KEY`, `AGENT_SERVER_ADDR`, `INSTALL_URL`, `CLIENT_RELEASE_VERSION`, `IMAGE_TEMPLATE`, `DRAIN_DELAY`, telemetry | chart | server; the scheduler takes `AGENT_SERVER_ADDR` and `INSTALL_URL` for user data |
| Object store, workspace buckets, ECR registry, repository and host role, fleet account, networks, node role and instance profile, `AWS_REGION` | values | server, scheduler |
| Cloudflare zone | values | server |
| `FLEET_IMAGES`, `FLEET_MAX_HOSTS` (running hosts per account, databases' included; 20 when unset), `LOG_FORMAT` | env file | server, scheduler |
| `AGENT_DIST_DIR` | server image | server |
| Agent `--server`, `--gateway`, `--cloud-host-id`, `--agent-version`, `--agent-sha256` | launcher user data | agent on fleet hosts |
| Install `--database-host`, which runs the agent with `--database-host` and sets Docker to its own `overlay2` storage with `userns-remap` to `lazycloud-remap` (ids 4194304 to 6291455) | launcher user data, on a database pool host only | agent on fleet hosts |
| `OCI_RUNTIME=runsc`, with Docker's `runsc` and `runsc-docker` runtimes | node image | agent on fleet hosts |
| Docker Engine and containerd versions, from Docker's own packages | `internal/compute/docker.sh`, baked into the node image; launcher user data installs the same on a stock image | fleet hosts |

AWS credentials come from Pod Identity, ECR logins included. `deploy/check.sh`
fails when the chart gives a process a variable its binary does not read.

## Bring-up from scratch

Run applies from an operator machine with `AWS_PROFILE=default` after
`aws sts get-caller-identity` names the platform account. Before step 1, make
the state bucket and backend file (deploy/terraform/README.md), the operator
document in us-east-1 and the account's GitHub OIDC provider.

1. Apply `platform-core` with `cluster_api_cidrs` set to your address.
2. Apply `platform-deployment`. **Care:** it needs the operator document and
   a PlanetScale organization.
3. Apply `github`.
4. Run Node images and commit its `LAZYCLOUD_FLEET_IMAGES` into the env file.
5. Run Ship.
6. **Care:** apply `platform-deployment` again with `host_load_balancer` and
   `tcp_load_balancer` set to the hostnames from `kubectl -n lazycloud-prod
   get svc server-hosts server-tcp`. They exist only after the first sync.
7. Create the first administrator: `kubectl -n lazycloud-prod exec
   deploy/server -- /usr/local/bin/server admin create-user --email <owner>
   --admin`, then sign in with that email and provision billing through the
   service.

## Constraints

- LISTEN, the migration, metering and leader locks need a connection that
  keeps its session: `LAZYCLOUD_DATABASE_SESSION_URL`, a direct endpoint
  rather than a transaction pooler.
- A process that starts while another migrates retries the migration lock
  until it is free, so a server pod waits out the migrate Job, online index
  builds included. A failed online migration runs whole again at the next
  migrate and rebuilds only an index it left invalid.
- Node capacity installs before Argo CD, whose pre-install hooks need a node.
- Argo CD reads `deploy/argocd/apps` from main, and the deployment from `prod`.
- Only the prod environment's deploy key pushes `prod`; Deploy refuses a tag
  that is not on main.
- A region missing from `LAZYCLOUD_FLEET_IMAGES` launches no hosts.
- The WorkOS environment lists `<PUBLIC_URL>/auth/callback` as a redirect
  URI and `<PUBLIC_URL>/` as a sign-out redirect; sign-in and sign-out fail
  at WorkOS without them.
- The server reads the TCP certificate at start, so a renewal waits for the
  next release or restart.
- The server, scheduler and web images are linux/amd64; the Python bases
  are built for amd64 and arm64. The server image carries the agent archive
  of each host architecture, both complete: arm64 hosts are database pool
  hosts and joined machines.
- Real-EC2 fleet acceptance runs in `AWS_PROFILE=default` and only under the
  `cloudaccount` build tag:
  `LAZYCLOUD_EC2_ACCEPTANCE_PROFILE=default go test -tags cloudaccount -run TestRealEC2 ./internal/compute/`.
  It launches paid instances. `TestRealSTSVerifiesASignedHostHeader` runs
  under the same tag with `LAZYCLOUD_STS_ACCEPTANCE_PROFILE`. `default-test`
  serves only the connected-account checks.
- Managed database acceptance runs under the same tag against a deployed
  stack whose fleet launches database hosts, from a machine that reaches the
  stack's upload URLs:
  `LAZYCLOUD_TEST_ENDPOINT=<api url> LAZYCLOUD_TEST_TOKEN=<token> LAZYCLOUD_TEST_WORKSPACE=<id> LAZYCLOUD_EC2_ACCEPTANCE_FLEET=<fleet name> LAZYCLOUD_EC2_ACCEPTANCE_REGION=<region> go test -tags cloudaccount -timeout 30m ./acceptance/databasecheck`.
  It creates paid database hosts and terminates one of them.

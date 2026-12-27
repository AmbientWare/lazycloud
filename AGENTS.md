# Repository rules

This file holds what applies everywhere. The AGENTS.md nearest the code you
change adds its owner's rules; read it first. Add no CLAUDE.md or
CLAUDE.local.md: either one makes Claude Code skip every AGENTS.md.

## Architecture

- LazyCloud runs users' functions, endpoints, schedules, pods, sandboxes and
  databases on a shared fleet, from programs written with one of its SDKs.
- `cmd/server` serves the public API, the host connection (gRPC) and the edge
  that forwards workload traffic. `cmd/scheduler` runs execution planning,
  placement, the cloud fleet, cron, callbacks, email and sweeps. `cmd/agent`
  runs on each host and supervises its containers; `cmd/snapshotter` beside it
  serves image layers, disks and volume mounts. `cmd/supervisor` is PID 1 in
  every workload container and runs the workload's runner. `web/` is the
  dashboard and website, `python/` the CLI, Python SDK and runner, `go/` the
  Go SDK.
- Owners are the packages under `internal/`; each package comment names what
  it owns.
- PostgreSQL is the single durable authority. A transaction that changes state
  also calls `pg_notify`; listeners wake waiters and scheduler loops when it
  commits, and leader timers catch what no notification announces. There is no
  Redis. Object stores and host caches hold bytes.
- Host runtime code has no database access and reaches the control plane only
  through the host protocol. A container holds no platform credential: its SDK
  calls go through the supervisor's socket and the agent, and the server
  authorizes each against the container's current assignment and workspace.

## Every language is equal

- Supporting a language adds a runtime in `internal/runtimes`, a program owner
  in the CLI's `lazycloud.programs`, and its SDK and runner. No other owner
  decides by language, and no feature exists in only one SDK. SDKs and runners
  import no backend code; `go/` is its own module.
- What crosses between the platform and an SDK is JSON, with exported types as
  JSON Schema. A type one language has may travel only in a form every language
  can read. No SDK sends another its own serialized objects.
- The CLI sets one standard, not each language's own habit. A reference is a
  file and a registered name, `app:hello` or `billing.app:hello`, whatever the
  extension; `lazycloud deploy` alone deploys the folder's `app` file.
- `python_version` is a fact of an image: the agent mounts Python for whatever
  runs on one, pods included.

## Implementation

- Make the change right; don't patch.
  - Fix a defect where the wrong decision is made, then everywhere else the same
    pattern appears. Never stack a guard, default, retry or special case on a
    wrong rule; guard only causes outside our code.
  - Fit a new need in as if the design had always had it. Refactor what is in
    the way, and replace branches that keep growing with a type or one owner.
  - Remove what the change makes dead, move every caller and delete the old
    path in the same change, with no temporary compatibility code.
  - When two fixes with one premise have failed, test the premise before a
    third.
- Give each decision, state and value one owner and one copy. A cache or
  projection names its durable source and how it rebuilds.
- Domain modules own decisions, workflows and transitions; repositories own
  queries; binaries own composition and process lifetime. Transports validate,
  authorize, call one owner and map typed results.
- Add a package or process only for a concrete dependency, security, scaling,
  reuse or lifetime boundary. Define an interface at the consumer, for real
  substitution or an external boundary. No service locators, forwarding layers
  or abstractions only tests use.
- One production implementation everywhere, local deploy included: no fake
  success, weaker test backends, shims or fallbacks.
- Name code for its responsibility, with no language, version or legacy labels.
  Public protocol versions such as `/v1` are the exception.
- Use strong types for domain meaning. A zero value never stands for "omitted";
  absence, rejection and failure stay distinct.
- Suppress a linter finding only where the linter is wrong, with the reason
  beside it.
- Preserve product behavior unless the user asks for a redesign. Read consumers
  before changing contracts, statuses, defaults or ownership.
- Decide designs and tuning from production measurements, and back speed or
  simplification claims with before and after numbers.

## Tests

- A test earns its place when its failure means the product is broken: a user,
  an operator or another owner would notice. Spend them on what is costly to
  get wrong: authorization, money, data loss, concurrency, limits and contracts
  between owners. Not every change needs one.
- Test an owner through the entry points its callers use. A rewrite that keeps
  the behavior keeps every test passing.
- One test per rule, named for the rule. Variants are rows in its table; prefer
  a row in an existing test.
- No tests of internals, call counts, fakes, deleted code, libraries or
  generated code, nor of settings: prices, limits, timeouts and exact messages
  change on purpose.
- A test waits on the state it expects, never a fixed sleep, wall time, the
  machine's size or the live network. Tests that share no state run in
  parallel.
- Fakes of outside systems reproduce recorded provider behavior. A missing
  service or credential is a gap to name, not a reason to mock.
- A result every SDK must give is a row in `conformance/cases.json`, never a
  test per language.
- Owner tests live beside code; `acceptance/` covers cross-owner workflows.
  Tests that need root, a VM, Docker images or a cloud account stay out of the
  default `go test ./...`; run them with `deploy/local/test-vm.sh` before
  pushing when that boundary changes.

## Checks

Implement the whole change, then run the narrowest checks first, broaden when
shared behavior changed, and say which were not run. Done means you saw the
real thing work: the feature run or the value read, not a build that passed.

- Go: `docker compose -f compose.test.yaml up -d --wait`, then
  `go test -race ./internal/<package>/...`. In `go/`: `go test -race ./...`.
- Python, from the root: `uv run --group dev pytest -x <path>`.
- Web, in `web/`: `bun run test <file>` and `bun run typecheck`.
- Every formatter and linter as CI runs them: `./check.sh`; `--fix` applies the
  formatters first.

## Safety and delivery

- Preserve unrelated work in a dirty tree. Never copy another checkout's
  credentials, environment or runtime state, or put credentials in a workload.
- Inspect an external system before changing it, and delete only exact
  task-owned resources. State irreversible actions beforehand. Ask when
  architectural, public-contract, security, cost or destructive scope is
  unresolved.
- A refused tool call is a stop. Report it and wait; do not reroute it.
- The AWS default profile is the platform account: deployments and real EC2
  checks of the fleet run there, with tagged, short-lived resources removed
  afterwards. `default-test` is the second account that connected-account
  checks need, not a sandbox. Verify the profile and STS identity, and never
  change accounts to bypass a failure.
- One task branch and one PR per coherent change; follow-up fixes and delegated
  work go on the open PR. Run `pr-prep` before opening one.
- When delegating, assign disjoint files and verify returned work. Keep plans
  and progress outside the tree.
- Finish the requested scope, then stop. No attribution trailers or tool
  credits in commits, PRs or issues.

## Instructions and skills

- Update the owning AGENTS.md when the user sets a recurring rule. Write down
  only what an agent could not learn from the code, say it once, and prefer a
  lint, type or test that makes the mistake impossible.
- Shared skills live in `.agents/skills`; `.claude/skills` links there. A
  skill's description says what it does and when to use it. Its body states the
  outcome, the rules and known hazards, and leaves the method to the agent.
  `pr-prep` and `no-comments` are deliberate checklists and keep their steps.
- Use `simple` for every chat reply and `unslop` for prose.

# Repository rules

Guidance lives in AGENTS.md files, which Claude Code reads natively. Add no
CLAUDE.md or CLAUDE.local.md to the repo: either one makes Claude Code skip
every AGENTS.md.

## Architecture

- Processes: `cmd/server` serves the public API, the host connection (gRPC)
  and the edge that forwards workload HTTP, WebSocket and TCP traffic.
  `cmd/scheduler` runs execution planning, placement, the cloud fleet, cron,
  callbacks, email and sweeps; replicas share passes through advisory locks
  and one elected leader runs the timers. `cmd/agent` runs on each host and
  supervises its containers. `cmd/snapshotter` runs beside it and serves
  lazily read image layers, disks and volume mounts. `cmd/supervisor` is
  PID 1 in every workload container and runs the workload's runner over the
  local runner protocol. `web/` is the dashboard.
- A workload with a handler names its runtime, the SDK it is written with.
  `internal/runtimes` defines each one: how its runner starts, how handlers
  are named and what the image must hold. The Python runner is
  `python/runner`; a Go program carries its own, from `go/`. The CLI's
  `lazycloud.programs` loads each kind of program. Supporting a language adds
  a runtime and a program owner; no other owner decides by language.
  `python_version` is a fact of an image: the agent mounts Python for
  whatever runs on one, pods included.
- What crosses between the platform and an SDK is language neutral: arguments,
  results, failures, queue and map values are JSON, and exported types are
  JSON Schema. A type one language has may travel only in a form every
  language can read. No SDK sends another its own serialized objects.
- Owners are packages under `internal/`: control (apps, releases), execution
  (admission, attempts, container lifecycle, replica counts), scheduling
  (placement), compute (hosts, fleet, agent releases), identity, billing,
  storage, images, edge, schedules, secrets, observability, notifications,
  databases (managed Postgres and Valkey; composes control, execution,
  compute, storage, secrets and billing).
  Each package comment names what it owns.
- PostgreSQL is the single durable authority. A transaction that changes
  state also calls `pg_notify`, and `internal/database` listeners wake the
  waiters and scheduler loops once it commits; leader timers catch work no
  notification announces. There is no Redis. Object stores and host caches
  hold bytes.
- Host runtime packages (agent, supervisor, diskengine) have no database
  access and reach the control plane only through the host protocol;
  depguard in `.golangci.yml` enforces it.
- Contracts live in `contracts/`: `openapi.yaml` (public API),
  `host/v1/*.proto` (host session, data and container link) and
  `runner.yaml` (local runner protocol). Go bindings come from `go generate`
  (oapi-codegen, buf, sqlc), Python models from `datamodel-codegen` profiles
  in pyproject.toml, TypeScript types from `bun run apigen`. Regenerate every
  binding in the change that edits a contract.
- Containers hold no platform credential. In-container SDK calls go to the
  container API socket the supervisor serves; the agent forwards each call
  as `ContainerAPI` tagged with the container, and the server authorizes it
  against the container's current assignment and workspace.
- `migrations/` is one ordered SQL chain; `server migrate` and server start
  apply it. A file whose first line is `-- online` runs outside a
  transaction, one statement at a time, for concurrent index builds; each
  statement must be safe to repeat. Migrators take the lock by retrying,
  never by blocking in it, which would stall an index build.
- Egress is what a workload sends past the platform. Every path that answers
  a caller with a workload's bytes counts them through the edge's
  `OpenFlow`, and the agent counts what a container sends out itself. A
  container reaches the platform's and its workspace's buckets only through
  its host's storage forward, which counts none of it.

## Ownership and implementation

- Backend and host runtime are Go; the CLI is Python; each SDK and its runner
  are in their own language; the frontend is TypeScript. SDKs and runners
  import no backend code.
- Name code for its responsibility: execution, scheduler, agent. No language,
  version or legacy labels; public protocol versions such as `/v1` are the
  exception.
- Domain modules own decisions, workflows and transitions. Repositories own
  queries. Binaries own composition and process lifetime. Transports validate,
  authorize, call one owner and map typed results.
- Give each decision, state and value one owner and one copy, as listed under
  Architecture. A cache or projection names its durable source and how it
  rebuilds.
- One package per owner. Add a package or process only for a concrete
  dependency, security, scaling, reuse or lifetime boundary.
- Pass dependencies explicitly from main. Define an interface at the consumer,
  and only for real substitution or an external boundary. No service locators,
  forwarding layers, or abstractions used only by tests.
- One production implementation everywhere, local deploy included: no fake
  success, weaker test backends, shims or fallbacks. A change that replaces a
  path deletes the old one.
- Fix a defect where the wrong decision is made, then look for the same
  pattern elsewhere. Correct or delete the rule that makes it rather than
  stacking defaults, guards or retries; guard only causes outside our code.
- Fix what a linter reports. Suppress a finding only where the linter is
  wrong, with the reason beside it.
- Preserve product behavior unless the user asks for a redesign.

## Development

- One root Go module with a pinned `toolchain`; code generators and linters
  are `tool` dependencies in go.mod. `go/`, the Go SDK users import, is its
  own module and imports nothing from the root one. Keep dependencies small
  and justified.
- Strong types for anything with domain meaning: typed identifiers and typed
  string constants for enums, checked for exhaustive switches; no untyped maps
  for domain data. A zero value never stands for "omitted". Distinguish
  absence, rejection and failure.
- No package-level mutable state and no init side effects. Keep mutex scopes
  narrow and never hold one across network, disk or channel waits.
- Every goroutine has an owner that waits for it and a context that stops it.
  Bound queues, in-flight work and concurrency.
- Wrap errors with context (`%w`) and match them with errors.Is/As. Never
  ignore a returned error or panic for an expected failure. No unsafe or cgo
  without a documented need.
- Use uv from the root for Python, Ruff for formatting and Bun for web. SDK
  and runner support Python 3.11+. Use Pydantic at Python wire boundaries.
- Read consumers before changing contracts, statuses, defaults or ownership.
- Update the owning AGENTS.md when the user sets a recurring rule.

## Data and contracts

- Filter, aggregate and project in SQL. Batch reads and writes. Recurring work
  scans live or due resources, not retained history.
- Name the invariant behind each transaction, lease and lock. Fence stale
  owners and keep retries bounded. A batch failure never discards successful
  results.
- APIs return typed errors, keep operation IDs stable and paginate
  collections. A contract change updates SDK, CLI, runner and web consumers
  together; no hand-maintained parallel schemas.
- Authorize each requested workspace against token scope and membership. Only
  an administrator may reach tenant workspaces without membership. Worker
  commands must also match current assignment authority.
- Separate wire, storage and domain types only where meanings differ.
- A deployed migration is frozen; add a new one for each change. Production
  resets and data imports need separately authorized scope.

## Acceptance

- A test earns its place when its failure means the product is broken: a
  user, an operator or another owner would notice. Delete a test when nobody
  can name the failure it prevents.
- Test an owner through the entry points its callers use. A rewrite that
  keeps the behavior keeps every test passing.
- One test per rule. Its name states the rule, a failure points at that rule,
  and variants are rows in its table, not new tests.
- Spend tests on what is costly to get wrong: authorization, money, data
  loss, concurrency, limits and contracts between owners. Not every case and
  not every change needs one; prefer a row in an existing test.
- No tests of internals, call counts, fakes or deleted code. No tests of
  settings: prices, limits, timeouts and exact messages change on purpose.
  No tests of the standard library, an SDK, a framework or generated code.
- A test gives the same result on every run and every machine. It waits on
  the state it expects, never a fixed sleep; never compares wall time; never
  assumes the machine's size or speed; never reaches the live network.
  Tests that share no state run in parallel.
- Owner tests are fast enough to run before every push.
- Fakes of outside systems reproduce recorded provider behavior, never assumed
  behavior. Missing services or credentials are gaps to name, not a reason to
  mock.
- A result every SDK must give is a row in `conformance/cases.json`, never a
  test per language. A new language adds its app there and an entry in
  `languages.json`.
- Owner tests live beside code; `acceptance/` covers cross-owner workflows
  against real PostgreSQL, Docker and the managed runtime. Tests that need
  root, a VM, Docker images or a cloud account stay out of the default
  `go test ./...`; run them through `deploy/local/test-vm.sh` before pushing
  when that boundary changes.
- Implement the whole change before testing it. Run the narrowest checks
  first, broaden when shared behavior changed, and say which were not run:
  - Go: `docker compose -f compose.test.yaml up -d --wait`, then
    `go test -race ./internal/<package>/...`. The Go SDK: `go test -race ./...`
    in `go/`.
  - Python: `uv run --group dev pytest -x <path>`.
  - Web, in `web/`: `bun run test <file>` and `bun run typecheck`.
  - Every formatter and linter as CI runs them: `./check.sh`; `--fix`
    applies the formatters first.
- Decide designs and tuning from production measurements, and back
  simplification or speed claims with before/after numbers.

## Skills

Shared skills live in `.agents/skills` (Codex, Cursor); `.claude/skills` links
there because Claude Code reads only that path. Edit them there, never in a
personal copy. Each skill loads from its description, which says what it does
and when to use it, key use case first. A skill's body states the outcome and
the rules it must meet, not a procedure; the agent chooses how, subagents
included. Helper scripts and known hazards are optional tools. `pr-prep` (a
numbered checklist, each step ticked only on evidence) and `no-comments`
keep their steps.

Apply `simple` to every chat reply and `unslop` to every piece of prose.

### Engineering principles

These skills come from [pstack](https://github.com/cursor/plugins/tree/main/pstack)
under the MIT license in `.agents/skills/no-comments/LICENSE`, kept as
written so they can be refreshed. They do not load on their own: read
`.agents/skills/<name>/SKILL.md` when its moment comes. Where one disagrees
with this file, this file wins.

- Designing: `architect`, `principle-foundational-thinking`,
  `principle-model-the-domain`, `principle-type-system-discipline`,
  `typescript-best-practices`, `principle-redesign-from-first-principles`,
  `principle-experience-first`.
- Boundaries and shared state: `principle-boundary-discipline`,
  `principle-separate-before-serializing-shared-state`,
  `principle-make-operations-idempotent`.
- Changing code: `principle-subtract-before-you-add`,
  `principle-laziness-protocol`, `principle-minimize-reader-load`,
  `principle-migrate-callers-then-delete-legacy-apis`,
  `principle-outcome-oriented-execution`,
  `principle-sequence-verifiable-units`, `principle-build-the-lever`.
- Bugs: `principle-fix-root-causes`, `principle-attack-the-premise`, `tdd`.
- Tests: `principle-test-behavior-not-implementation`.
- Before calling work done: `principle-prove-it-works`, `blast-radius`,
  `why`.
- Numbers: `principle-explain-the-number`, `benchmark-checklist`.
- A correction given twice: `correct`,
  `principle-encode-lessons-in-structure`.

## Safety and delivery

- Inspect dirty trees and preserve unrelated work. Never copy another
  checkout's credentials, environment or runtime state; local backends use
  their own databases and development credentials.
- Inspect external systems before changing them. Delete only exact task-owned
  resources. State irreversible actions beforehand. Ask when architectural,
  public-contract, security, cost or destructive scope is unresolved.
- A refused tool call is a stop. Report it and wait; do not reroute it.
- AWS default is the platform account: deployments and real EC2 checks of
  the platform fleet run there, with tagged, short-lived resources removed
  afterwards. default-test is the second account that connected-account
  checks need, not a sandbox. Verify profiles and STS identity. Never change
  accounts to bypass a failure or copy credentials into workloads. CI uses
  OIDC.
- One task branch and one PR per coherent change; follow-up fixes and
  delegated work go on the open PR. Run `pr-prep` before opening one.
- When delegating, assign disjoint owners and files, and verify returned work.
  Keep plans and progress outside the tree.
- Finish the requested scope, then stop. No attribution trailers or tool
  credits in commits, PRs or issues.

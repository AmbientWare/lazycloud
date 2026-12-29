# Repository rules

These apply everywhere. The AGENTS.md nearest the code you change adds its
owner's rules; read it first. Add no CLAUDE.md or CLAUDE.local.md: either one
makes Claude Code skip every AGENTS.md.

## Architecture

- README.md maps the directories. Owners are the packages under `internal/`,
  and each package comment names what it owns.
- PostgreSQL is the single durable authority. A transaction that changes state
  also calls `pg_notify`; listeners wake waiters and scheduler loops when it
  commits, and leader timers catch what no notification announces. Object
  stores and host caches hold bytes. There is no Redis.
- Host code (agent, traffic program, snapshotter, supervisor) reaches the
  control plane only through the host protocol. A container holds no platform
  credential: its SDK calls go through the supervisor's socket and the traffic
  program, and the server authorizes each against the container's current
  assignment and workspace.
- The agent may restart at any time and nothing open through it may be cut:
  requests, API calls and pod or storage connections belong to the traffic
  program, which finishes what it holds beside the build that replaces it.

## Every language is equal

- A language is a runtime in `internal/runtimes`, a program owner in the CLI's
  `lazycloud.programs`, its SDK and its runner. No other owner decides by
  language, and no feature exists in only one SDK. SDKs and runners import no
  backend code.
- What crosses between the platform and an SDK is JSON, with exported types as
  JSON Schema. A type one language has may travel only in a form every language
  can read.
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
  - Fit a new need in as if the design had always had it: refactor what is in
    the way, and replace branches that keep growing with a type or one owner.
  - Move every caller and delete the old path in the same change. No shims,
    fallbacks or temporary compatibility code.
  - When two fixes with one premise have failed, test the premise before a
    third.
- Give each decision, state and value one owner and one copy. A cache or
  projection names its durable source and how it rebuilds.
- Domain modules decide, repositories query, binaries compose. Transports
  validate, authorize, call one owner and map typed results.
- Add a package, process or interface only for a concrete boundary: dependency,
  security, scaling, reuse, lifetime or real substitution. Nothing only tests
  use.
- One production implementation everywhere, local deploy included.
- Name code for its responsibility, with no language, version or legacy labels.
  Public protocol versions such as `/v1` are the exception.
- Use strong types for domain meaning. A zero value never stands for "omitted";
  absence, rejection and failure stay distinct.
- Suppress a linter finding only where the linter is wrong, with the reason
  beside it.
- Preserve product behavior unless the user asks for a redesign. Read consumers
  before changing contracts, statuses, defaults or ownership.
- Tune from production measurements, not guesses.

## Tests

- A test exists because its failure means the product is broken for a user, an
  operator or another owner. Spend them on authorization, money, data loss,
  concurrency, limits and contracts between owners. Most changes need a row in
  an existing test or nothing.
- Test an owner through the entry points its callers use, one test per rule.
  Nothing on internals, call counts, fakes, libraries, generated code, or
  settings such as prices, limits, timeouts and exact messages.
- Only a broken product may fail a test. It waits on the state it expects, never
  a sleep or a deadline it has to beat, and assumes nothing about cores,
  memory, disk, order, random picks, other tests or the live network.
- Before pushing, see each new or changed test fail with its rule broken, then
  pass at the size of CI's runner, 4 threads on 2 cores: `taskset -c 0-3 go test
  -race -count=5 <packages>`, the same prefix for pytest and vitest, and
  `deploy/local/test-vm.sh` for host tests. CI is not where you find out.
- A test that fails for a reason outside the product, yours or not, is fixed at
  its cause or deleted at once. Never rerun CI, retry, skip or raise a limit to
  get past it.
- Fakes of outside systems reproduce recorded provider behavior. A missing
  service or credential is a gap to name, not a reason to mock.
- A result every SDK must give is a row in `conformance/cases.json`.
  `acceptance/` covers cross-owner workflows. Tests that need root, a VM, Docker
  images or a cloud account stay out of the default `go test ./...`; run them
  with `deploy/local/test-vm.sh` before pushing when that boundary changes.

## Checks

Implement the whole change, then run the narrowest checks first, and say which
were not run. Done means you saw the real thing work: the feature run or the
value read, not a build that passed.

- Go: `docker compose -f compose.test.yaml up -d --wait`, then
  `go test -race ./internal/<package>/...`. In `go/`: `go test -race ./...`.
- Python, from the root: `uv run --group dev pytest -x <path>`.
- Web, in `web/`: `bun run test <file>` and `bun run typecheck`.
- `go generate ./...` leaves no diff, and `./check.sh` passes; `--fix` applies
  the formatters first.

## Safety and delivery

- Preserve unrelated work in a dirty tree. Never copy another checkout's
  credentials, environment or runtime state, or put credentials in a workload.
- Inspect an external system before changing it, and delete only resources the
  task created. Ask when architectural, public-contract, security, cost or
  destructive scope is unresolved.
- A refused tool call is a stop. Report it and wait; do not reroute it.
- The AWS default profile is the platform account: deployments and real EC2
  checks of the fleet run there, with tagged, short-lived resources removed
  afterwards. `default-test` is the second account that connected-account
  checks need, not a sandbox. Verify the profile and STS identity, and never
  change accounts to bypass a failure.
- One task branch and one PR per coherent change; follow-up fixes and delegated
  work go on the open PR. Run `pr-prep` before opening one.
- Delegated agents get disjoint files, and you verify what they return. Keep
  plans and progress outside the tree.
- Finish the requested scope, then stop. No attribution trailers or tool
  credits in commits, PRs or issues.

## Instructions and skills

- When the user sets a recurring rule, or a mistake happens twice, make it
  impossible with a type, lint or test. Only what those can't hold becomes a
  line in the owning AGENTS.md, said once.
- A skill states the outcome, the rules and known hazards, and leaves the method
  to the agent. `pr-prep` and `no-comments` are deliberate checklists.
- Use `simple` for every chat reply and `unslop` for prose.

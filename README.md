# LazyCloud

LazyCloud runs functions, endpoints, cron jobs, pods and sandboxes on cloud
CPUs and GPUs. Options beside each function name what it needs; LazyCloud
builds the image, places containers on capacity and stops them when the work
is done. There is an SDK for Python and one for Go. User documentation lives in
[docs/](docs/index.mdx).

## Layout

- `cmd/` and `internal/`: the Go server, scheduler, host agent, snapshotter,
  traffic program and in-container supervisor, one package per owner.
- `contracts/`: the public OpenAPI document, the host protocol, the local
  runner protocol and the image layer format. Go, Python and TypeScript
  bindings are generated from them.
- `migrations/`: the PostgreSQL schema.
- `python/lazycloud`: the Python SDK, and the `lazycloud` CLI every project
  uses. `python/runner`: the runner that executes Python code inside containers.
- `go/`: the Go SDK, a module of its own with its runner built in.
- `conformance/`: the results every SDK must give.
- `examples/`: the projects `lazycloud example` downloads, in every language.
- `connector/`: the coding-agent plugin, and the skills and rules
  `lazycloud stack` installs.
- `web/`: the website and dashboard.
- `deploy/`: images, the Helm chart, Terraform and the local stack.
- `acceptance/`: cross-owner Go tests against real services.
- `docs/`: the public documentation.
- `marketing/brand/` holds the logo, fonts and licenses. Use the
  [video skill](.agents/skills/lazycloud-video/SKILL.md) for production.

Each release publishes `go/`, `examples/` and `connector/` to the public
repositories `lazycloud-go`, `lazycloud-examples` and `lazycloud-connector`.
They are edited only here.

[AGENTS.md](AGENTS.md) describes the architecture and development rules.

## Develop

```sh
deploy/local/run.sh start      # local stack; prints the SDK environment
./check.sh                     # every formatter and linter, as CI runs them
docker compose -f compose.test.yaml up -d --wait
go test -race ./...
(cd go && go test -race ./...)
uv sync --group dev && uv run --group dev pytest -x
(cd web && bun install && bun run dev)   # dashboard against 127.0.0.1:8080
(cd web && bun run test)
```

[deploy/local/README.md](deploy/local/README.md) covers the local stack and
[deploy/README.md](deploy/README.md) the production deployment.

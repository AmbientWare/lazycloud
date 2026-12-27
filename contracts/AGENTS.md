# Contracts

`openapi.yaml` is the public API, `app.yaml` the manifest a compiled program
describes itself with, `runner.yaml` the local runner protocol, `host/v1` the
host session, data and container link, and `imagefs/v1` the snapshotter's.
`go-names.json` lists names and what the Go exporter and the dashboard both
call them.

- A contract change regenerates every binding and updates the SDKs, CLI,
  runners and web together: `go generate ./...` for Go,
  `uv run --group dev datamodel-codegen --profile <name>` for each profile in
  pyproject.toml, and `bun run apigen` in `web/`. No hand-written copy of a
  schema.
- APIs return typed errors, keep operation IDs stable and paginate
  collections.

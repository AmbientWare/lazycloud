# Contracts

- A contract change regenerates every binding and updates the SDKs, CLI,
  runners and web together: `go generate ./...` for Go,
  `uv run --group dev datamodel-codegen --profile <name>` for each profile in
  pyproject.toml, and `bun run apigen` in `web/`. No hand-written copy of a
  schema.
- APIs return typed errors, keep operation IDs stable and paginate
  collections.

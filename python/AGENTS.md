# Python

- `lazycloud` is the public SDK and CLI and `runner` executes user code inside
  containers. `lazycloud.contracts` and `lazycloud._shared` hold the wire
  contracts and helpers they share. None imports backend code.
- Give reusable behavior one owner and one copy. Keep single-consumer helpers
  private; no catch-all utilities, forwarders or compatibility aliases.
- Boundary moves update metadata, callers, tests, docs, entrypoints and lockfiles
  together.

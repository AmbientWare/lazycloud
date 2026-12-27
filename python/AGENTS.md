# Python

`lazycloud` is the public SDK and CLI. `runner` executes user code inside
containers. `lazycloud.contracts` and `lazycloud._shared` hold the wire
models and helpers both load. `tests` holds their shared test helpers.

- Keep a helper with one consumer private to it. No catch-all utility
  modules.
- Moving a module between packages updates metadata, entry points, callers,
  tests, docs and `uv.lock` in the same change.
- The SDK and runner support Python 3.11 and later. Use Pydantic models at wire
  boundaries.

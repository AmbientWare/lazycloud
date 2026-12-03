# Runner

`runner` loads a user's handler and runs attempts inside the container,
serving the local runner protocol to the supervisor. Transport, heartbeats,
result transfer and draining belong to the host runtime.

- From `lazycloud`, import only `_shared`. Startup loads no API client, API
  models or terminal; `tests/test_startup_imports.py` holds the list.
- The runner ships in the read-only managed runtime the agent mounts into
  each container.
- A failed handler import or `on_start` hook reports `load_failed` with the
  user's error and exits. Never serve without initialized state.
- Attempts above a load's declared concurrency are a protocol error.
  Concurrent attempts share one interpreter as threads.
- Keep an attempt's identity and output in context variables, never process
  globals. Install stdout routing once.

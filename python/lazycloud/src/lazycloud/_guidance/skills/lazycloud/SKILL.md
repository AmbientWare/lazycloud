---
name: lazycloud
description: Build, change, deploy and debug anything that runs on LazyCloud. Use before writing or changing LazyCloud code, and when a deploy or a remote call fails or is slow.
metadata:
  managed-by: lazycloud stack
---

# LazyCloud

A workload's decorator is its whole definition. Nothing is set in a
dashboard, so a deploy makes the cloud match the code.

## The loop

1. Call the function directly, or `.local()`. It runs in your process for
   free, and the decorator's settings don't apply.
2. `uv run lazycloud run module:function ARGS` makes one real call in a cloud
   container, which proves those settings.
3. `uv run lazycloud serve module:handler` keeps a preview up and syncs each
   saved file. Use it while editing an endpoint.
4. `uv run lazycloud deploy module` keeps it running. Add `--diff` to preview
   and `--prune` to remove workloads the code no longer declares.

Add `--json` to `run` and `deploy` when you read the result yourself. Stdout
is one JSON document and a failure exits nonzero.

## Pick the workload

| Need | Use |
| --- | --- |
| Background work, batch jobs, GPU tasks | `@app.function` |
| The same on a timer | `@app.function(cron=...)`, times in UTC |
| One HTTP route backed by a function | `@app.endpoint` |
| A FastAPI or Starlette app, streaming | `app.asgi(...)` |
| WebSocket messages | `@app.realtime` |
| A server command you already have | `app.pod(...)` |

## Defaults that surprise

- A workload runs one container, one call at a time, until it has an
  `Autoscaler` or `concurrency`. A `.map()` runs its inputs one after
  another.
- `max_pending_tasks` is small, and `.map()` submits every input at once.
- Functions retry, so one call can run several times. Endpoints don't.
- A function's timeout is long and an endpoint's is short.
- CPU and memory start tiny. Set both for real work.
- Capacity is preemptible. A reclaimed call starts over.
- Endpoints need a bearer token unless `authorized=False`.
- Arguments and results have a size cap.

The current numbers are in
`https://docs.lazycloud.dev/concepts/resources.md`.

## Rules

- Top-level imports must resolve on your machine, because the CLI imports the
  module. Import a package that only exists in the image inside the function.
- `Image.from_uv(".")` installs exactly what `uv.lock` pins. Your own code
  travels by source sync, so editing it never rebuilds the image.
- Load models and open clients in `on_start`, once per container, not in the
  function body.
- Print with `flush=True` so log lines appear as they happen.
- Staging and production are separate workspaces. `LAZYCLOUD_WORKSPACE`
  picks one in CI.

## Read before you write

| Task | Reference |
| --- | --- |
| Storing data | [storage](references/storage.md) |
| Credentials and configuration | [secrets](references/secrets.md) |
| Fan-out and scaling | [scaling](references/scaling.md) |
| HTTP APIs | [apis](references/apis.md) |
| Timeouts and retries | [reliability](references/reliability.md) |
| Something failed or is slow | [debugging](references/debugging.md) |

Option names and everything else are in the docs. Any page reads as Markdown
with `.md` appended, for example
`https://docs.lazycloud.dev/concepts/resources.md`, and
`https://docs.lazycloud.dev/llms.txt` lists every page. Check an option there
before using one you haven't seen in this skill.

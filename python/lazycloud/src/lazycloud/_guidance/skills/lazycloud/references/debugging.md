# Debugging

Read what happened before changing anything. The `fix` skill has the method,
and this page has where LazyCloud keeps the evidence.

```bash
uv run lazycloud task list --limit 20 --app <app>
uv run lazycloud task show <task-id>
uv run lazycloud logs --task-id <task-id> -n 1000
uv run lazycloud logs --deployment <name> --follow --show-timestamp
uv run lazycloud deploy <module> --diff
```

`--debug` on any command prints the full traceback.

## Narrow it down

1. Does `.local()` fail too? Then it's the code, not the platform.
2. Does `uv run lazycloud run` fail where `.local()` passes? Then it's the
   image, a secret, a volume or the resources.
3. Does `run` pass and the deployment fail? Then the deployment is stale or
   in another workspace. Check `uv run lazycloud workspace list` and deploy
   again.

## Common causes

| Symptom | Cause and fix |
| --- | --- |
| Sign-in or workspace error | `lazycloud login`, or `LAZYCLOUD_TOKEN` in CI. Pick the workspace with `lazycloud workspace use` or `LAZYCLOUD_WORKSPACE`. |
| No app or handler found | Name the object, as in `reports:summarize_sales`, and run from the project root. |
| Function is not deployed | A call from inside a container targets the deployment. Deploy the whole app so both sides exist. |
| Function is not accepting tasks | The deployment is stopped or the app is paused. `deployment start` or `app resume`. |
| Queue limit exceeded | Raise `max_pending_tasks` to at least the batch size. |
| Every container is busy, or `429`, `503`, `504` | Out of slots. Raise `workers`, `concurrency` or `max_containers`, or keep one warm. |
| Payload too large | Pass a volume path or an artifact ID instead of the data. |
| Lost to preemption | Set `preemptible=False`. |
| An upstream task failed | `task show` on the upstream task has the real error. |
| `ModuleNotFoundError` on your machine | The CLI imports the module locally. `uv add` the package, or import it inside the function. |
| `ModuleNotFoundError` in the container | The package is missing from the `Image`, or `uv.lock` is stale. Run `uv sync`. |
| Killed with no traceback | Out of memory. Raise `memory`. |

`https://docs.lazycloud.dev/platform/troubleshooting.md` lists the exact
messages.

## Slow

A pending task names its reason. "Every container is busy" for longer than
a start means the workload is at `max_containers`.
The dashboard's task view shows the time each start stage took.
[scaling](scaling.md) covers the settings.

## Rules

- Fix the cause. Don't raise a timeout or add a retry to hide a failure.
- Don't delete a volume, a secret or an app to "start clean" without asking.
  Deleting a deployment keeps its data, and deleting a volume doesn't.
- Report what the logs said, not a guess.

Docs: `https://docs.lazycloud.dev/concepts/tasks-and-logs.md`.

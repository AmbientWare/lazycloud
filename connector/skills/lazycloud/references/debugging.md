# Debugging

Read what happened before changing anything. The `fix` skill has the method,
and this page has where LazyCloud keeps the evidence.

```bash
lazycloud task list --limit 20 --app <app>
lazycloud task show <task-id>
lazycloud task logs <task-id> --tail 1000
lazycloud workload logs <name> --follow --timestamps
lazycloud deploy --plan
```

`--debug` on any command prints the full traceback.

## Narrow it down

1. Does `.local()` fail too? Then it's the code, not the platform.
2. Does `lazycloud run` fail where `.local()` passes? Then it's the image, a
   secret, a volume or the resources.
3. Does `run` pass and the deployed workload fail? Then its version is old or
   in another workspace. Check `lazycloud workspace list` and deploy again.

## Common causes

| Symptom | Cause and fix |
| --- | --- |
| Sign-in or workspace error | `lazycloud login`, or `LAZYCLOUD_TOKEN` in CI. Pick the workspace with `lazycloud workspace use` or `LAZYCLOUD_WORKSPACE`. |
| No file, app or workload found | Name the file and the registered name, as in `app:summarize_sales`, and run from the project root. |
| Function is not deployed | A call from inside a container needs the deployed function. Deploy the whole app so both sides exist. |
| The function is stopped or its app is paused | `workload start` or `app resume`. |
| Queue limit exceeded | Raise `max_pending_tasks` to at least the batch size. |
| Every container is busy, or `429`, `503`, `504` | Out of slots. Raise `workers`, `concurrency` or `max_containers`, or keep one warm. |
| Payload too large | Pass a volume path or an artifact ID instead of the data. |
| Lost to preemption | Turn `preemptible` off. |
| An upstream task failed | `task show` on the upstream task has the real error. |
| `ModuleNotFoundError` on your machine | The CLI imports the file locally. `uv add` the package, or import it inside the function. |
| `ModuleNotFoundError` in the container | The package is missing from the `Image`, or `uv.lock` is stale. Run `uv lock`. |
| A Go program doesn't compile | `go build ./...` shows why. A package that needs cgo can't be used. |
| A command such as `ffmpeg` isn't found | Install it in the `Image`. |
| The CLI can't read how the program described its apps | The CLI and the SDK are different versions. Upgrade both. |
| Killed with no error | Out of memory. Raise `memory`. |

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
  Deleting a workload keeps its data, and deleting a volume doesn't.
- Report what the logs said, not a guess.

Docs: `https://docs.lazycloud.dev/concepts/tasks-and-logs.md`.

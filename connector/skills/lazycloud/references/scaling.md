# Scaling and fan-out

Capacity is containers times what each container handles at once. Both start
at one.

## Fan out over known inputs

```python
@app.function(
    max_pending_tasks=5000,
    autoscaler=Autoscaler(max_containers=50, tasks_per_container=1),
)
def process_page(url: str) -> int: ...


sizes = list(process_page.map([(url,) for url in urls]))
```

```go
var processPage = app.Function("process_page", process, lazycloud.FunctionOptions{
	MaxPendingTasks: 5000,
	Autoscaler:      &lazycloud.Autoscaler{MaxContainers: new(50), TasksPerContainer: 1},
})

for size, err := range processPage.Map(ctx, pages) {
	...
}
```

- Use `.map()`, not a loop of `.remote()` calls. Each input is one call's
  arguments, a tuple in Python and the input struct in Go, and results come
  back in input order.
- Without an `Autoscaler` the whole batch runs in one container, one input
  at a time.
- `max_pending_tasks` must be at least the batch size, because `.map()`
  submits everything at once.
- A failed input raises in Python when the loop reaches it, while the others
  still run. `return_exceptions=True` yields the error in its place, as Go
  always does. When every item must succeed, start the calls with `spawn_map()`
  and collect them with `gather`, which fails when one did.
- One call per container (`tasks_per_container=1`) keeps a crash or an
  out-of-memory kill to one input.
- Each call writes its own output path. See [storage](storage.md).
- Make the unit of work small enough to retry cheaply.

## Fan out over work found along the way

A crawl or a tree walk doesn't know its inputs up front. A few long-lived
workers drain a `Queue`, and a `Map` records what has been seen. The queue
has no acknowledgement, so this fits work that tolerates a lost or repeated
item.

## Concurrency inside one container

| Work | Setting |
| --- | --- |
| CPU-bound function | `concurrency=N`, one process per call |
| GPU model or I/O-bound function | `concurrency=N` with `in_process`, threads or goroutines share one loaded model |
| GPU model over HTTP | one worker, higher `concurrency` |
| I/O-bound API | one worker, high `concurrency` |
| CPU-bound endpoint in Python | one worker per CPU, `concurrency` of 1 or 2 |
| CPU-bound endpoint in Go | one worker, which uses every CPU |

Workers don't share memory, so each one loads its own copy of a model. Set
`tasks_per_container` to the container's real concurrency: `concurrency` for
a function, `workers * concurrency` for an endpoint.

## Cold starts

- Load once in `on_start`. Loading in the function body repeats per call.
- `keep_warm` keeps an idle container up for that long.
- `min_containers` of 1 on the autoscaler keeps one container up always, for
  an API whose first request can't wait. It bills while it runs.
- Keep weights in a volume and the image small. Smaller CPU and memory
  reservations start faster.
- A slow call is first a question of whether it started a container at all.
  `lazycloud task show <task-id>` gives the timing.

## Cost

Every warm container bills while it runs. Set `max_containers` to what the
budget allows, and add `min_containers` or a long `keep_warm` only where a
person waits on the first response.

Docs: `https://docs.lazycloud.dev/concepts/scaling.md`,
`/concepts/cold-starts.md`, `/concepts/functions.md`.

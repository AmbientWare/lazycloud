# Scaling and fan-out

Capacity is containers times what each container handles at once. Both start
at one.

## Fan out over known inputs

```python
from lazycloud import App, Autoscaler

app = App("pages")


@app.function(
    cpu=1,
    memory="1Gi",
    timeout_seconds=600,
    retries=2,
    max_pending_tasks=5000,
    autoscaler=Autoscaler(max_containers=50, tasks_per_container=1),
)
def process_page(url: str) -> int: ...


results = list(process_page.map([(url,) for url in urls]))
```

- Use `.map()`, not a loop of `.remote()` calls. Each tuple is one call's
  arguments and results come back in input order.
- Without an `Autoscaler` the whole batch runs in one container, one input
  at a time.
- `max_pending_tasks` must be at least the batch size, because `.map()`
  submits everything at once.
- `.map()` yields `None` for a failed input. When every item must succeed,
  use `spawn_map()` and check each outcome:

```python
calls = process_page.spawn_map([(url,) for url in urls])
outcomes = [call.result(wait=True) for call in calls]
failed = [outcome.error for outcome in outcomes if not outcome.ok]
```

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
| GPU model or I/O-bound function | `concurrency=N, in_process=True`, threads share one loaded model |
| GPU model over HTTP | `workers=1`, higher `concurrency` |
| CPU-bound endpoint | one worker per CPU, `concurrency` of 1 or 2 |
| Async or I/O-bound API | one worker, high `concurrency` |

Workers don't share memory, so each one loads its own copy of a model. Set
`tasks_per_container` to the container's real concurrency: `concurrency` for
a function, `workers * concurrency` for an endpoint.

## Cold starts

- Load once in `on_start`. Loading in the function body repeats per call.
- `keep_warm` keeps an idle container up for that many seconds.
- `Autoscaler(min_containers=1)` keeps one container up always, for an API
  whose first request can't wait. It bills while it runs.
- Keep weights in a volume and the image small. Smaller CPU and memory
  reservations start faster.
- A slow call is first a question of whether it started a container at all.
  `uv run lazycloud task show <task-id>` gives the timing.

## Cost

Every warm container bills while it runs. Set `max_containers` to what the
budget allows, and add `min_containers` or a long `keep_warm` only where a
person waits on the first response.

Docs: `https://docs.lazycloud.dev/concepts/scaling.md`,
`/concepts/cold-starts.md`, `/concepts/functions.md`.

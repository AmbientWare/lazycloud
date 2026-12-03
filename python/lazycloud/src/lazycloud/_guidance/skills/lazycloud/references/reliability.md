# Timeouts, retries and repeats

A function call can run more than once, after a failure or a preemption.
Write every function so a second run is harmless.

## Safe to repeat

- Key each write on the input: an upsert on a natural key, an output path
  named after the task or the input, a "done" marker checked first.
- Send an idempotency key to any outside API that charges, emails or books.
- If a call can't be made safe, give it `retries=0` and
  `preemptible=False`.

## Settings

```python
@app.function(timeout_seconds=600, retries=2, retry_delay_seconds=30)
def fetch_page(url: str) -> int: ...
```

- `timeout_seconds` caps one attempt. Set it near what the work needs,
  because the default lets a hung call bill for a long time.
- `retries` counts extra attempts. An attempt retries when the code raised, timed out, or lost its
  container. An import error or a failing `on_start` fails at once.
- `RetryPolicy` adds exponential backoff and chooses which failures retry.
  Use it for flaky networks. Leave timeouts out of it when a timeout means
  the input is too large.
- A preempted attempt requeues without spending a retry. A task preempted
  too often fails.

## Long jobs

```python
@app.function(cpu=4, memory="16Gi", timeout_seconds=6 * 3600, retries=0, preemptible=False)
def train(config: dict[str, float]) -> str: ...
```

`retries=0` avoids repeating hours of work and `preemptible=False` keeps the
machine. Save checkpoints to a volume so a new run resumes instead of
starting over.

## Outside calls

Every HTTP, database and model-API call inside a workload takes its own
timeout, shorter than the workload's. Raise on failure and let the retry
policy decide. Don't loop on `except` inside the function.

## Schedules

A scheduled run that overlaps the previous one queues behind it. Write the
job so a late or doubled run does no harm, and pick a timeout shorter than
the interval.

Docs: `https://docs.lazycloud.dev/concepts/timeouts-and-retries.md`,
`/concepts/schedules.md`.

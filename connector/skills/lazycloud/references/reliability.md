# Timeouts, retries and repeats

A function call can run more than once, after a failure or a preemption.
Write every function so a second run is harmless.

## Safe to repeat

- Key each write on the input: an upsert on a natural key, an output path
  named after the task or the input, a "done" marker checked first.
- Send an idempotency key to any outside API that charges, emails or books.
- If a call can't be made safe, set `retries` to 0 and turn `preemptible` off.

## Settings

```python
@app.function(timeout=600, retries=2, retry_delay=30)
```

```go
lazycloud.FunctionOptions{Timeout: 10 * time.Minute, Retries: new(2), RetryDelay: 30 * time.Second}
```

- The timeout caps one attempt. Set it near what the work needs, because the
  default lets a hung call bill for a long time.
- `retries` counts extra attempts. An attempt retries when the code failed,
  timed out, or lost its container. Code that doesn't load or a failing
  `on_start` fails at once.
- `RetryPolicy` adds exponential backoff and chooses which failures retry.
  Use it for flaky networks. Leave `timeout` out of its `retry_on` when a
  timeout means the input is too large.
- A function reads its deadline from `lazycloud.current_task_deadline()` in
  Python and `ctx.Deadline()` in Go. Stop early and save progress before it.
- A preempted attempt requeues without spending a retry. A task preempted
  too often fails.

## Long jobs

For hours of work, set a timeout that covers it. No `retries` avoids repeating
it, and `preemptible` off keeps the machine. Save checkpoints to a volume so a
new run resumes instead of starting over.

## Clean up

`on_stop` flushes a buffer or closes a client when a container is told to stop.
It has two seconds, and a container that crashed or was killed never runs it.
Save what must last in the call itself.

## Outside calls

Every HTTP, database and model-API call inside a workload takes its own
timeout, shorter than the workload's. Raise or return the error and let the
retry policy decide. Don't loop on failures inside the function.

## Schedules

A scheduled run that overlaps the previous one queues behind it. Write the
job so a late or doubled run does no harm, and pick a timeout shorter than
the interval.

Docs: `https://docs.lazycloud.dev/concepts/timeouts-and-retries.md`,
`/concepts/schedules.md`.

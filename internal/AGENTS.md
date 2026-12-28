# Backend and host runtime

- Every goroutine has an owner that waits for it and a context that stops it.
  Bound queues, in-flight work and concurrency.
- Never hold a mutex across network, disk or channel waits.
- Filter, aggregate and project in SQL. Batch reads and writes. Recurring work
  scans live or due resources, not retained history.
- A state change converges to the right end however often it runs and wherever
  the last run stopped. Give concurrent writers their own rows before reaching
  for a lock.
- Fence stale owners of a lease or lock and keep retries bounded. A batch
  failure never discards successful results.
- Authorize each requested workspace against token scope and membership. Only
  an administrator may reach tenant workspaces without membership. Worker
  commands must also match current assignment authority.
- Egress is what a workload sends past the platform. Every path that answers a
  caller with a workload's bytes counts them through the edge's `OpenFlow`, and
  the agent counts what a container sends out itself. A container reaches the
  platform's and its workspace's buckets only through its host's storage
  forward, which counts none of it.

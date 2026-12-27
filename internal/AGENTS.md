# Backend and host runtime

`internal/` holds the owners the binaries in `cmd/` compose.

- Replicas of the scheduler share passes through advisory locks, and one
  elected leader runs the timers.
- Pass dependencies explicitly from main. Code generators and linters are
  `tool` dependencies in go.mod. Keep dependencies few and justified.
- Every goroutine has an owner that waits for it and a context that stops it.
  Bound queues, in-flight work and concurrency.
- Keep mutex scopes narrow and never hold one across network, disk or channel
  waits.
- Never panic for an expected failure. No unsafe or cgo without a documented
  need.
- Filter, aggregate and project in SQL. Batch reads and writes. Recurring work
  scans live or due resources, not retained history.
- A state change converges to the right end however often it runs and wherever
  the last run stopped. Give concurrent writers their own rows before reaching
  for a lock.
- Name the invariant behind each transaction, lease and lock. Fence stale
  owners and keep retries bounded. A batch failure never discards successful
  results.
- Authorize each requested workspace against token scope and membership. Only
  an administrator may reach tenant workspaces without membership. Worker
  commands must also match current assignment authority.
- Separate wire, storage and domain types only where meanings differ.
- Egress is what a workload sends past the platform. Every path that answers a
  caller with a workload's bytes counts them through the edge's `OpenFlow`, and
  the agent counts what a container sends out itself. A container reaches the
  platform's and its workspace's buckets only through its host's storage
  forward, which counts none of it.

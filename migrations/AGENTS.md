# Migrations

`migrations/` is one ordered SQL chain; `server migrate` and server start apply
it.

- A deployed migration is frozen; add a new one for each change. Production
  resets and data imports need separately authorized scope.
- A file whose first line is `-- online` runs outside a transaction, one
  statement at a time, for concurrent index builds. Each statement must be safe
  to repeat.
- Migrators take the lock by retrying, never by blocking in it, which would
  stall an index build.

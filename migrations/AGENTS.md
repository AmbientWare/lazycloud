# Migrations

- A deployed migration is frozen; add a new one for each change. Production
  resets and data imports need separately authorized scope.
- A file whose first line is `-- online` runs outside a transaction, one
  statement at a time, for concurrent index builds. Each statement must be safe
  to repeat.

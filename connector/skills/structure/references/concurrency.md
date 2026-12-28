# Shared state and repeats

## Shared state

Before two actors share state, ask what happens if the other changes it at
the same moment. If the answer isn't "nothing", separate them.

- When several actors might write the same thing, first ask whether they
  need one shared thing or are each publishing their own fact. Default to
  giving each its own, and merge where the state is read.
- Two workers each writing their own field into one document is still
  shared mutation.
- Only when one shared target is a real requirement, serialize access in
  structure: a single writer, a lock, a transaction or compare-and-swap. A
  convention is not concurrency control.
- Never hold a lock across a network call or a wait.
- Bound every queue, pool and count of in-flight work.
- Every background task has an owner that waits for it and a way to stop
  it.

## Repeats

Design every state-changing operation to reach the correct state however
many times it runs and wherever the previous run stopped.

- Derive each step from the state that exists, not from what the last run
  meant to do. Read the current state, compare it with the goal and apply
  only the difference.
- Anything a run leaves behind must be recognizable as stale by the next
  run. Write to a temporary path and rename it into place.
- Key a write on its input, so a second run changes nothing. Send an
  idempotency key to an outside system that charges or notifies.

## Tests

- What happens if this runs twice?
- What if the previous run stopped at each possible point?

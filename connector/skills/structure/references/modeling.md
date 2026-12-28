# Data and state

Get the data shape right before writing logic. Define the core types early,
trace how each is read and written, and choose structures that match the
common paths.

- Encode the domain in a data structure instead of scattering it across
  conditionals. The right structure makes invalid states impossible to
  write and deletes branches.
- Use a state machine instead of several booleans, a typed model instead of
  loose parameters, and a table or registry instead of branching spread
  across files.
- A fixed set of choices is an enumerated type, and every branch over it
  handles every case.
- Derive a value instead of storing a copy that must be kept in sync.
- "Missing", "rejected" and "failed" are three results. A zero or empty
  value never stands for "missing".
- Don't force it. Keep boring code when the shape is clear, local and
  unlikely to grow. Distrust an abstraction that adds indirection without
  removing branches or invalid states.

## Signs this was skipped

- A feature grows an if/else chain by one more branch.
- A second boolean must stay in sync with the first.
- The same assumption about a shape is repeated across files.

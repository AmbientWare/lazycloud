# Modules, layers and services

## Reader load

Reader load is the work needed to understand code: the layers to trace
between a question and its answer, and the hidden or changing state to hold
in mind.

- Collapse layers that only forward: a wrapper with one caller, an adapter
  with no second implementation, a pass-through method.
- Shrink the scope of state. Prefer a return value to a mutation, a local
  to a field, a field to module state, and module state to a global.
- State an invariant once, where the data is created, not in every
  consumer.

## Layers

- Entry points take input and shape output. Logic decides. Storage and
  outside clients read and write. Calls go one way, and no layer skips the
  one below it.
- A layer exists because it holds a different kind of knowledge. Add one
  only when that is true.

## Grouping

- Group by feature or subject, so one change touches one place. Grouping by
  kind of code spreads each feature across the tree.
- Add a module when a responsibility needs a home, a directory when it has
  several files, and a package when something must import it without the
  rest.
- No circular dependencies. Two modules that need each other are one
  module, or are missing a third that both depend on.

## Size

- A file has one responsibility you can state without "and". Split one that
  takes scrolling to find things in, by responsibility and never only to
  cut length.
- A function does one thing. Deep nesting, or a comment that marks
  sections, means it is several functions.

## Services and processes

- Add a service or process only for a concrete boundary: it scales,
  deploys, fails or is secured differently, or it needs a dependency the
  rest must not have.
- Each service owns its data. Others go through its interface and never
  read its storage.
- The contract between two services is written once and typed, and both
  sides are generated from it or checked against it. A contract change
  updates every consumer in the same change.
- A call between services can fail, be slow or arrive twice. Give it a
  timeout and make the receiver safe to repeat.
- Dependencies are wired together in one place, at startup. Nothing looks
  up its own.

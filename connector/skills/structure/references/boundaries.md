# Boundaries

A boundary is anywhere data enters or leaves code you control.

## Input

- Validate, narrow types and handle errors at the boundary. Parse raw data
  into your own types there, once.
- Inside, trust the types. No second validation and no redundant null
  checks.
- Keep transport and framework types out of the logic. Logic lives in plain
  functions with no framework dependency, and the entry point that calls
  them is thin.
- When two values share a primitive type but mean different things, give
  each its own type and validate it once at creation.
- When a schema owns a shape, derive the type from it. Don't hand-write a
  parallel one.

## Outside systems

- One module per outside system. Only that module imports its SDK, knows
  its addresses and receives its credentials.
- That module returns your types and raises your errors. The other system's
  shapes and exceptions stop there.
- It sets the timeout and owns any retry. Callers don't wrap it in their
  own.
- Create a client or connection once, at startup, and pass it to what needs
  it. No function opens its own.
- Read configuration once, in one place, and pass the values in.

## Output

- What leaves is a shape you chose, not an internal object serialized as it
  happens to be.
- Callers can tell "not found", "not allowed" and "failed" apart.
- A secret is never returned or logged.

## Tests

- Is this data crossing a boundary right now? If not, the validation is
  redundant.
- Can this be a plain function the entry point just calls? If yes, extract
  it.
- Could the outside system be swapped by changing one module? If not, it
  has leaked.

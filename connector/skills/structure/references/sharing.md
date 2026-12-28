# Shared code and duplication

## Before adding

Search for what you are about to write. If it exists, use it, or move it to
where both callers can reach it.

## One source of truth

- Don't repeat the same choice in several places. Put the decision behind
  one function or value and pass the result along.
- A constant, limit, message or schema is defined once. Everything else
  imports it or is generated from it. Hand-synced copies drift.
- The second time the same logic appears, give it one home.
- Code that looks alike but changes for different reasons is not a
  duplicate. Ask: if one changes, must the other? If not, leave them apart.
- Remove duplicated structure, not every repeated line.

## Where a helper lives

- One caller: private, beside that caller.
- Several callers in one feature: inside that feature.
- Callers across features: in the module that owns the subject the helper
  is about, named for what it does.
- No catch-all modules. A file named for a kind of code has no owner, so
  everything lands in it.
- A helper takes what it needs as arguments and returns a result. It reads
  no global state and reaches into no caller.

## Across packages or services

- Shared code is a contract. Every change reaches every consumer, so keep
  it small and slow to change.
- Share types, contracts and pure functions. Don't share code that holds
  state or decides for one consumer.
- A flag in shared code that serves one consumer means the code belongs to
  that consumer.
- A change to a shared piece updates every consumer and checks each one.

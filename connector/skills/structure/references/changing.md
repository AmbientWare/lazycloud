# Changing, refactoring and removing

## Subtract first

Remove complexity first, then build on the simpler base.

- Take out dead code, redundant checks and unused options before adding.
- Cut to the minimum before polishing.
- Design for observed use. No option, validator or guard nobody asked for.
- Leave the design a little simpler than you found it.

## Replace, don't keep both

When a new path replaces an old one, move every caller and delete the old
one in the same change. No compatibility layer, no old and new paths side
by side, no flag that picks between them. Update tests to the new contract
and delete tests that only protect the old internals.

This holds when you control every caller. Something outside users depend
on needs a planned change.

A rename misses uses in strings, docs and configuration. Search for the old
name afterwards.

## Refactor

A refactor changes structure and keeps behavior. A bug or a missing feature
found on the way is a separate change.

1. Pin the behavior with a test or a recorded output before moving
   anything. A type check is not a pin.
2. Name the target shape: what would be built today.
3. Subtract.
4. Move in small steps that each keep the pin passing. Move code unchanged
   first, then improve it.
5. Prove the behavior is unchanged on the real thing.
6. If nothing became easier to read, revert it.

## Order of work

Split work into small units that each end in a state you can check, and
don't start the next until the current one passes.

---
name: structure
description: Decide how code is organized and who owns what. Use before adding or moving code, when designing a feature, and when code is duplicated, tangled or hard to follow.
metadata:
  managed-by: lazycloud stack
---

# Structure

## Before writing code

Trace every part of the system the change touches. Sketch two different
shapes for it (types, signatures, module boundaries) and pick the one where
each piece of state has one owner, each task has one way to do it, and
callers need to know least.

When a requirement doesn't fit the current design, redesign as if it had
been an assumption from the start, then deliver that in small steps. When
workarounds repeat, the design is wrong.

## By situation

| When | Read |
| --- | --- |
| Data comes in or goes out, or an outside system is called | [boundaries](references/boundaries.md) |
| New state, a new feature, or a growing chain of conditions | [modeling](references/modeling.md) |
| The same logic is needed twice, or a helper needs a home | [sharing](references/sharing.md) |
| Adding a module, layer, package or service, or a file has grown | [modules](references/modules.md) |
| Replacing, refactoring or removing something | [changing](references/changing.md) |
| Two actors touch the same thing, or work can run twice | [concurrency](references/concurrency.md) |

## Check

- Can a new reader answer "where does this come from?" and "what can change
  it?" in half a minute?
- Does any decision now have two homes?
- Did the change leave anything unused?

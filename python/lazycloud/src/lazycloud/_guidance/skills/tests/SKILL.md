---
name: tests
description: Decide what to test and how. Use before touching a test, and when a test is flaky or slow.
metadata:
  managed-by: lazycloud stack
---

# Tests

A test is a claim about what users of the code can observe through its
interface: return values, errors, state they can read back, and effects on
outside systems. Private helpers, call order and intermediate data are
implementation.

## Judge every test against two edits

- **Break the behavior.** If the test still passes, it proves nothing. The
  usual causes are a loose assertion, an expected value computed by the code
  under test, and an assertion on data the test built itself.
- **Change the internals** and keep every observable result. If the test
  fails, it is pinned to the implementation.

Keep a test that catches the first edit and survives the second. Rewrite or
delete the rest.

## What to test

Spend tests on what is costly to get wrong: who may do what, money, data
loss, work that runs twice, limits, and the contract between two owners.
Not every change needs a test, and a new case is usually a row in an
existing one.

Don't test settings that change on purpose, the language, a framework,
generated code or deleted code.

## How

- Drive the code through its public interface with a concrete input, and
  derive the expected value from the requirement.
- What an outside system receives is behavior. A call to an internal helper
  is not.
- Pair "this never happens" with a case where it does.
- Assert the error type callers branch on, not the message.
- One test per rule, named for the rule. Variants are rows.
- Use the real thing where it is cheap. Fake only what you don't control,
  and make the fake behave as the real system was seen to behave.
- A test gives the same result on every run and every machine. Wait for the
  state you expect instead of sleeping, never compare wall-clock time, and
  never reach the live network.
- Tests share no state, so they run in any order and in parallel.

## A bug

When the bug has a cheap test path, write the test first and watch it fail
for the right reason, then fix. If the only possible test needs broad
setup, brittle fakes or slow infrastructure, use the closest check you can
run instead. No test beats a bad one.

## When a test fails

Find out whether the test or the code is wrong before changing either.
Never weaken an assertion, add a retry or skip a test to get a passing run.

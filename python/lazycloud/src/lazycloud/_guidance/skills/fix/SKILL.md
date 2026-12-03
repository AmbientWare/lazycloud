---
name: fix
description: Find and fix the cause of a bug. Use when something is broken, fails, behaves wrong or is flaky, before changing any code.
metadata:
  managed-by: lazycloud stack
---

# Fix

Fix the fault, not the place where it surfaced. The root cause is the first
place the system did something it should not do, or failed to handle a
state it should handle.

1. **Reproduce it.** Run the failing thing yourself and watch it fail. If it
   won't fail, tighten the conditions or add logging until it does.
2. **Find the cause.** List the candidate explanations, then rule them out
   with evidence from a run, taking the check that removes the most each
   time. When state is unclear, log it and read it. Don't guess.
3. **Judge the state.** Ask whether the state that triggered the symptom is
   legitimate. If it is, handle it where the code broke. If it should never
   exist, find what produced it.
4. **Make the smallest change the evidence justifies.** A change that might
   help is a hypothesis. When the evidence refutes it, revert it.
5. **Fix the pattern.** Find every place with the same fault.
6. **Verify the same way it failed.** The original reproduction now passes.
   Passing tests show the tested branches, not that the bug is gone.
7. **Add a regression test when it is cheap.** It fails before the fix and
   passes after. The `tests` skill has the rules.

## Never

- Add a guard, a retry, a longer timeout or a swallowed error to make the
  symptom go away.
- Change a test to match wrong behavior.
- Fold another bug you found into this fix. Report it and keep it separate.

If the deciding fact took a long dig, add the cheap signal that would have
shown it at first look.

## Report

What was broken, the root cause, the fix and how it was verified, with the
failing and then passing output.

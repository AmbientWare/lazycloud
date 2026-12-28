---
name: review
description: Final review of a change. Use when asked to review or prepare a branch, before opening a pull request, and before calling a change done.
metadata:
  managed-by: lazycloud stack
---

# Review

Work this list top to bottom on the branch's whole diff against the main
branch. Tick a step only on evidence: a command's output, or the lines you
read. Fix what you find, then start the step again.

1. **Read the whole diff.** Every changed line, and what it now does
   differently that the diff doesn't spell out.
2. **It does what was asked.** Nothing missing, and nothing nobody asked
   for.
3. **Bugs.** For each changed function, ask what happens with empty input,
   a missing record, a second run, two runs at once and a failure halfway.
   Every error is handled or passed up.
4. **What it breaks elsewhere.** Callers are quick to list, so look where a
   search stops: stored data, the shape other systems receive,
   configuration, timing, code several steps downstream. Find the one fact
   the change is safe because of and prove it by running real code. If you
   can't, write "unproven".
5. **Security.** No secret in code, logs or history. Every entry point
   checks who is calling and that they may touch this record. Input is
   validated at the boundary.
6. **Structure.** The change meets the `structure` skill: one owner, no
   second copy, no layer that only forwards.
7. **Dead code.** Nothing unused, including the path a new one replaced.
8. **LazyCloud.** Anything that runs in the cloud meets the `lazycloud`
   skill.
9. **Tests.** The risky behavior has a test, and every test meets the
   `tests` skill.
10. **Words.** Comments, docs and messages meet the `writing` skill, and
    the docs match the new behavior. Anything a person sees meets the
    `design` skill.
11. **It works.** Run the feature and read the real result. A passing
    build, a self-report or cached output is not proof. When a check fails,
    suspect the check before the system.
12. **Checks pass.** Run the project's formatter, linter and tests, and
    read the output.
13. **History and pull request.** Both meet the `commits` skill. Open a
    pull request only when asked.

## Report

One line per step that found something, with what was fixed. Then what is
still open and what was not run. No praise and no summary of the diff.

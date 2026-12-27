---
name: correct
description: "Find the mistakes agents keep repeating in this repo and make each one impossible. Use for /correct, or when the user gives the same correction twice."
disable-model-invocation: true
---

# Correct

Assume the next agent sees only the files it opened, copies the nearest example and takes the shortest path that compiles. Change the repo so that path is right.

Read recent reverts, review comments, instruction files and comments that explain workarounds. A mistake counts once it has happened twice. Fix each kind at the highest level that works:

1. Structure: one owner for the state, one way to do the task, internals hidden, the old way deleted.
2. Types, or a lint whose error names what to use instead. If the pattern is common, fail only when a change adds more.
3. A test of the behavior.
4. A line in the owning AGENTS.md, only for a judgment call nothing above can hold. Drop it once the mistake can't happen.

Prove each new check fails on a real past mistake, and run it in `./check.sh` or CI. One commit per kind.

Report each kind with its evidence, the level you chose and why a higher one didn't work.

Adapted from [pstack](https://github.com/cursor/plugins/tree/main/pstack) under the MIT license in [no-comments](../no-comments/LICENSE).

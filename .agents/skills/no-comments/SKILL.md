---
name: no-comments
description: "The repo's only comment rule. Use when writing or reviewing any comment, docstring or field comment, including the ones a change added, and in pr-prep. Spawns Comment Sicko, fixes accepted findings and offers encodings for claimed constraints."
---

# No comments

When you write code, the keep list in [comment-sicko.md](comment-sicko.md) is the whole rule. Write no comment it would kill.

## Scope

Use the caller's files or diff. Otherwise use the current diff against the base branch, default `main`, including the working tree.

## Steps

1. Spawn a subagent with [comment-sicko.md](comment-sicko.md) as its brief. Pass the scope. Do not restate its rules.
2. Check its report and diff, and defer to its fresh view. Reject application-code edits, edits outside the scope, deletions the keep list protects, and `MUST KILL` reasons that are false. Restore a comment only with proof that an exact exception covers it; a keep survives only with proof it is about something we cannot change. In doubt, it stays deleted. Before ruling on a thin `IMPORTANT` or `do not remove`, trace its symbol or read the commits and PR discussion that introduced it. Look for lint and type suppressions it missed; one that hides a correctness or safety rule is a `MUST KILL`. Revert and rerun one rejected report with the failure named. Reject a second, report it open, and fail `/no-comments`.
3. Fix trivial accepted flags directly: delete a dead path, drop a parameter, use the real API. When a fix needs a new shape, sketch it once for the whole accepted set: types, signatures, module boundaries, one owner for each piece of state.
4. Implement the smallest root-cause fix in scope and remove every named workaround. The root `AGENTS.md` does not widen the scope: report a root cause or an instance outside it as open. Never bolt on symptom guards.
5. Constraint comments say `do not remove`, `do not change wording`, or `talk to X before changing`. Leave keeps about things we cannot change. Offer the cheapest in-scope type, runtime, test, or CI lint. Wait for interactive approval. Unattended and eval require caller pre-approval. If approved, encode then delete. Otherwise delete, report the constraint open, and sketch out-of-scope work.
6. Report the deletion count, restored comments, reruns, sketch, fixes, encoding offers, encodings, unenforced constraints, and other open work.

Adapted from [pstack](https://github.com/cursor/plugins/tree/main/pstack) under the MIT license beside this file.

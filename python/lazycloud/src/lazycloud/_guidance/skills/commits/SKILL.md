---
name: commits
description: Keep git history and versions readable. Use before any git change to history, when writing a pull request, and when cutting a version.
metadata:
  managed-by: lazycloud stack
---

# Commits and versions

## Before committing

- Read the status and the diff. Commit only what belongs to this change,
  and leave unrelated edits alone.
- Never commit a secret, data or build output. If one is staged, unstage it
  and say so.
- The checks pass, or the message says what doesn't.

## Commits

- One purpose per commit. A change to structure and a change to behavior
  are separate commits.
- Order commits so the sequence proves the work: the removal before the
  reshape, the failing test before the fix. Each commit stands on its own.
- The message is one line that says what changed for the reader, in the
  present tense. Add a body only for a reason the diff can't show.
- A fix to a commit you haven't pushed folds into it.

## Branches

- Work on a branch, never on the main one. One branch and one pull request
  per change, and follow-up fixes go on the open one.
- Bring the branch up to date before asking for review.
- Rewrite history only on your own branch, and push it with
  `--force-with-lease`.
- Commit and push when asked, not on your own initiative.

## Pull requests

The title says what changes for the user. The body is a briefing a reviewer
reads in a minute, with these parts and no empty ones: why, what changed,
what it could affect, how it was verified, what was not checked.

## Versions

- The main branch is always deployable, and whatever is deployed matches a
  commit on it. Commit before deploying.
- The version lives in one place, and a tag marks each commit that shipped.
- Raise the last number for a fix, the middle for a feature, the first for
  a change that breaks callers.
- Roll back by deploying the last good commit again, then fix forward on a
  branch.

## Undo

Prefer a revert for anything already pushed. Before a command that discards
work, say what it will remove and wait for a yes.

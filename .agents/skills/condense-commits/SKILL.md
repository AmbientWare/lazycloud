---
name: condense-commits
description: Rewrite the current branch's history into a few small, direct commits with the same final tree, and push when asked. Use when the user asks to condense, squash, regroup, clean up or tidy a branch's commits.
---

# Condense commits

Rewrite everything since the merge base with `origin/main`, and nothing on
main, into a short history a reviewer can read commit by commit.

- **Same tree.** Keep a backup branch at the old head until the push lands.
  `git diff <backup> HEAD` must be empty. Uncommitted work is committed in a
  group or left as it was.
- **Groups by purpose,** usually three to six: a migration and its queries, a
  contract and its regenerated bindings, a UI flow. Split by what the code does,
  not by file or when it was written. Dropped attempts and fix-ups appear
  nowhere.
- **Each commit stands.** It builds and passes lint on its own where the split
  allows. One-line messages in the repo's style.
- **Safety.** Rebase first if the branch is behind. Push only when asked, with
  `--force-with-lease`, to the branch's own remote. Never rewrite `main` or
  another person's branch, and never bare `git stash`.

Report the new commits, whether the tree check passed and whether it was
pushed.

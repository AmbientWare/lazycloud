---
name: pr-prep
description: Final review of the current branch before a PR, then put the PR up. Run it before opening or proposing any PR, and when the user asks to review, clean up, trim tests on or prep a branch, or to "put up a PR". An eight-step checklist, each step ticked only on evidence.
---

# PR prep

Work the steps in order over the current branch against `origin/main`,
uncommitted work included. `/pr-prep [title]` gives the PR title.

- Put the eight steps in your task list. Tick one only after seeing its
  evidence: command output, a grep, a finding fixed. An unfinished step stays
  unticked and goes in the report with why. A one-line diff runs every step.
- Touch only what the branch added, changed, duplicated or made dead. Keep
  behavior and the look as the user last approved them.
- Never bare `git stash`, never deploy, and push or open a PR only when this
  request asks for it.

## Checklist

1. **Current with main.** Fetch, then rebase on `origin/main` or merge it in.
   On a conflict keep main's change and re-apply the branch's intent.
   Evidence: `git merge-base --is-ancestor origin/main HEAD` succeeds.

2. **Bugs and architecture.** Read the AGENTS.md nearest each changed file,
   then every hunk. Look for wrong conditions, missed cases, races, swallowed
   errors, stale state and failure paths that leave the user stuck. Look past
   the diff too: stored rows, wire formats, older agents and clients still
   running, shutdown order. Then hold each hunk to "Make the change right;
   don't patch" in the root AGENTS.md; each breach is a finding.
   Evidence: the findings, each fixed at its source or named in the report.

3. **Comments.** Run `no-comments` on the branch's diff, working tree included,
   and fix or report each flag it accepts.
   Evidence: its report.

4. **Duplicate code.** Search by what the code does, never by its name:
   - each helper, constant, condition, query, type, component and block of six
     lines or more the branch added. Merge the third copy of a pattern here,
     older copies included;
   - types that restate another, or a generated one, field for field;
   - fixtures, factories and fakes with a second definition;
   - parameters every caller passes the same way, functions that only forward,
     and interfaces with one implementation.

   Evidence: per added definition, the grep and what it found; the merges.

5. **Dead code and files.**
   - **Removed.** Grep code, tests, docs and dynamic imports for each name the
     branch removed or renamed, and delete what is left.
   - **Superseded.** For each thing the branch added, name the older one that
     did the job. If nothing reaches it, delete it with its handler, queries,
     contract entry, bindings and tests. An operation in
     `contracts/openapi.yaml` is used only when the web (`web/src` outside
     `generated`), an SDK, the CLI, a runner, a doc or a deploy probe calls it;
     a host message only when the agent or server sends it.
   - **Reported by tools.** `uvx vulture python/lazycloud/src python/runner/src
     --exclude '*/_examples/*,*_models.py' --min-confidence 60` and, in `web/`,
     `bunx knip --exclude enumMembers`. Fix or explain hits in files the branch
     touched; the public SDK's API shows as unused and stays.
   - **Left behind.** Scratch files, debug logs, and plans, notes or summaries
     an agent wrote.

   Evidence: empty greps, the superseded list, both tool outputs, and
   `git status` with no stray files.

6. **Tests.** Hold each added or changed test to the Tests rules in the root
   AGENTS.md. Delete one when you cannot name the failure a user, an operator
   or another owner would see.
   Evidence: one line per test with that failure and how it was seen to fail,
   its repeated run at CI's size, and
   `git diff origin/main | grep -nE '^\+.*(time\.Sleep|time\.Since|time\.sleep|waitForTimeout|setTimeout)'`
   showing nothing a test added.

7. **Docs.** Grep READMEs, AGENTS.md files and `docs/` for text about each
   behavior, command, route or setting the branch changed, and fix what is now
   wrong. Never add a note about the change itself.
   Evidence: the greps and the lines fixed.

8. **Checks and PR.** Run `go generate ./...`, `./check.sh` and every step of
   each workflow in `.github/workflows/` whose paths the branch touched, tests
   at CI's size. Then, only when asked for a PR: commit with one-line messages,
   open it on `main` with the user's title and a few bullets on what changed,
   and see its required checks pass. A failed check is fixed at its cause, never
   rerun.
   Evidence: the passing output, the PR link, green checks on the head commit.

## Fresh eyes

The author of a branch does not see its copies. Start one read-only agent for
step 2 and one for steps 4 and 5 together, with the step text and the diff but
not your conclusions. Ask for verified findings with file:line or the grep.
Check their evidence and make every edit yourself.

## Report

The PR link and "N of 8 steps ticked", what the review fixed, what the cleanup
cut (`git diff origin/main --shortstat`), and each unticked step with why.

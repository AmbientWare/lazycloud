---
name: pr-prep
description: Final review of the current branch before a PR, then put the PR up; run it before opening or proposing any PR. A short numbered checklist the agent works top to bottom and ticks off with evidence (bugs and architecture reviewed, bad comments removed, duplicate code merged, dead code and files removed, tests held to the Acceptance rules, docs updated, CI's checks passing, PR up). Use when the user asks to review, clean up, trim tests on or prep a branch for a PR, or to "put up a PR" after feature work.
---

# PR prep

Work the steps in order. Scope is the current branch against `origin/main`,
committed and uncommitted. `/pr-prep [title]` gives the PR title.

## How to run it

- Copy the checklist into your task list before you start, one task per step.
- Tick a step only after you have seen its evidence: a command's output, a
  grep, a finding fixed. Reasoning is not evidence.
- A step you cannot finish stays unticked and goes in the report with why.
  Never tick it or skip it quietly.
- No size exemption. A one-line diff runs every step.
- Keep behavior and the look as the user last approved them. Touch only what
  the branch added, changed, duplicated or made dead.
- Never bare `git stash`. Never deploy. Push and open a PR only when this
  request asks for it. A refused tool call is a stop.

## Checklist

1. **Current with main.** `git fetch origin main`, then rebase on
   `origin/main` or merge it in. On a conflict keep main's change and re-apply
   the branch's intent.
   Evidence: `git merge-base --is-ancestor origin/main HEAD` succeeds.

2. **Bugs and architecture.** Read the AGENTS.md nearest each changed file,
   then every hunk of `git diff origin/main`. Look for:
   - bugs: wrong conditions, missed cases, races, errors swallowed, state left
     stale, a failure path that leaves the user stuck;
   - architecture: a decision made outside its owner, a patch or guard where
     the owning rule should change, a layer reaching past its boundary, a new
     path beside an old one it should replace.

   Fix each finding where the wrong decision is made.
   Evidence: the list of findings, each fixed or named in the report.

3. **Comments.** Run the `no-comments` skill with the branch's diff against
   `origin/main` as its scope, working tree included. It owns the comment
   rule, so apply it as written. Fix or report each `MUST KILL` flag it
   accepts.
   Evidence: the skill's report, and
   `git diff origin/main -U0 | grep -nE '^\+.*(#|//|/\*|\*/|"""|<!--)'`
   showing only comments its keep list covers.

4. **Duplicate code.** A branch copies what its neighbours already do, so
   search by what the code does, never by its name. The third copy of a
   pattern is merged in this PR, the two older copies included. Check each:
   - every helper, constant, condition, query, type and component the branch
     added: grep the calls it makes and the literals it holds for one that
     does the same job;
   - every added block of six lines or more: look for a sibling of the same
     shape in the same owner and in the files the branch touched (error
     wrapping and mapping, load then not-found, row scans, transaction and
     `pg_notify` wiring, lease and status updates, query and mutation wiring,
     pending and toast handling);
   - every Go type, SQL query, Pydantic model and web type the branch added:
     one that restates another field for field reuses it, and a type that
     restates a generated one (oapi-codegen, sqlc, buf, `datamodel-codegen`,
     `bun run apigen`) is replaced by it;
   - every fixture, factory, fake and seed helper a test file defines: a
     second definition moves to a shared test helper in its owner's package
     or `conftest.py`, and no test imports helpers from another test file;
   - every flag, param and prop all callers pass the same way, every function
     that only forwards to one other, and every interface or base class with
     one implementation: remove it.

   One copy stays, living with the owner of what it wraps, and every caller
   points at it.
   Evidence: one line per added definition and block with the grep and what
   it found, and the merged copies named.

5. **Dead code and files.** Three sources, each checked:
   - **Removed.** For each name the branch removed, renamed or stopped using,
     grep code, tests, docs and dynamic imports and delete what is left:
     helpers, exports, imports, constants, CSS, fixtures, files, settings,
     props, tests of deleted code.
   - **Superseded.** For each endpoint, function, component, column, proto
     message and setting the branch added, name the older one that did the
     job. If nothing reaches it any more, delete it in this PR with its
     handler, owner code, queries, contract entry, regenerated bindings and
     tests. An operation in `contracts/openapi.yaml` counts as used only when
     the web (`web/src` outside `generated`), the SDK or CLI (`python/`), the
     runner, a doc or a deploy probe calls it; a host proto message only when
     the agent or server sends it.
   - **Reported by tools.** Run `uvx vulture python/lazycloud/src
     python/runner/src --exclude '*/_examples/*,*_models.py' --min-confidence 60`
     and, in `web/`, `bunx knip --exclude enumMembers`; Go's unused code is
     caught by `golangci-lint` in `./check.sh`. Fix or explain every hit in a
     file the branch touched; the public SDK's API shows up as unused and
     stays. Response fields no client reads, query params no client sends and
     dependencies nothing imports go too.

   Remove scratch files, debug logs and test scripts. Remove planning, notes,
   status and analysis files an agent wrote, old ones included: markdown
   plans, task lists, findings, summaries. AGENTS.md files, skills and
   each ad's `NOTES.md` stay.
   Evidence: the greps come back empty, the superseded list with each old
   path deleted or its live caller named, both tool outputs, and `git status`
   and `git diff origin/main --stat -- '*.md'` showing no stray files.

6. **Tests.** Hold every test the branch added or changed to the Acceptance
   rules in the root AGENTS.md. For each one, name the failure a user, an
   operator or another owner would see if it broke; a test with no answer is
   deleted. Then check each:
   - it calls an entry point its owner's callers use, not an internal;
   - it is a row in an existing test where one guards the same rule;
   - it pins no setting, exact message, call count, fake or implementation
     detail, and tests no library, SDK, framework or generated code;
   - it has no fixed sleep, wall-time comparison, machine-size or speed
     assumption, or live network call;
   - a test of code the branch deleted is deleted with it.

   Evidence: one line per added or changed test with the failure it guards,
   and `git diff origin/main -- '*_test.go' '*test_*.py' '*.test.ts*' '*.spec.ts'
   | grep -nE '^\+.*(time\.Sleep|time\.Since|time\.sleep|waitForTimeout|setTimeout)'`
   showing nothing the branch added.

7. **Docs.** For each behavior, rule, command, route or setting the branch
   changed, grep the README files, the AGENTS.md nearest the code and any
   other docs for text that describes it, and update what is now wrong. Add a
   line only for a rule or behavior a reader needs later, never a note about
   this change.
   Evidence: the greps, and each stale line fixed.

8. **Checks and PR.** Run `./check.sh`, then the steps in the workflows under
   `.github/workflows/` whose paths the branch touched (`go.yml`, `web.yml`,
   `python.yml`, `deploy-checks.yml`) and see each pass. A contract change
   also regenerates every binding. Then, only when asked for a PR:
   commit with one-line messages and no attribution lines, open the PR on
   `main` with the user's title and a few bullets on what changed, link it to
   the thread, and see its required checks pass.
   Evidence: the passing output, the PR link, green checks on the head commit.

## Subagents

Steps 2, 4 and 5 each need a fresh read, because the author of a branch does
not see its copies. Start one read-only agent on the diff for step 2 and one
for steps 4 and 5, in one message. Step 3 spawns its own through
`no-comments`.
Give each the step text, the diff and the changed files, not your
conclusions. Ask for verified findings only, each with both file:line
locations or the grep that shows no caller.
You own every edit, and you tick a step only after checking the agent's
evidence yourself.

## Report

One line with the PR link and "N of 8 steps ticked", then at most three
bullets: what the review found and fixed, what the cleanup cut with the net
lines from `git diff origin/main --shortstat`, and each unticked step with
why.

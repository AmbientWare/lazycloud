---
name: cicd
description: Set up or change the pipeline that checks every change and deploys to LazyCloud. Use when asked for CI, CD, automatic deploys or a staging and production split, and when a pipeline run fails.
metadata:
  managed-by: lazycloud stack
---

# CI and deploys

The pipeline does two jobs. Every pull request runs the checks a developer
runs before pushing. A commit that passes them deploys from the pipeline, so
nobody deploys by hand.

The workflow and the setup commands are in
[GitHub Actions](references/github-actions.md). Adapt them to the project.

## Before writing

- Read the workflows the repository already has and extend them. A second
  pipeline that runs the same checks is a second copy.
- Find the commands the project runs locally, in `AGENTS.md`, `pyproject.toml`
  or a `Makefile`. CI runs those commands and no others.
- Find the file that defines the app. A root file named `app` needs no name in
  the deploy, and any other file is named, so the deploy covers every workload.
- Run `lazycloud workspace list` and show the person the workspaces
  they have. Ask which one each stage deploys to, and offer the choice
  below. A missing one comes from `lazycloud workspace create
  <name>`, which needs an administrator and switches the CLI to the new
  workspace, so the person runs it.

## Pick the stages

- **One workspace.** Every commit on the main branch deploys to it. This
  fits a project with no users to protect yet.
- **Staging and production.** Recommend this once anyone depends on the
  project. Each stage is its own workspace, and code moves from one to the
  next by tag.

With two stages, a merge to the main branch deploys nothing:

1. A `staging-<date>` tag on a main branch commit deploys staging.
2. A `production-<date>` tag on a commit that already holds a staging tag
   deploys production, normally the latest one.

The date is today's, as in `staging-2026-03-14`, and a second tag on the
same day ends in `.2`. The pipeline refuses any tag on a commit outside the
main branch, and a production tag on a commit with no staging tag. It can't
tell whether the staging deploy passed, so read that run before cutting the
production tag. The person cuts the tags. Cut one for them only when asked.

## Checks

- A stale lockfile fails the run instead of resolving new versions:
  `uv sync --locked` in Python, `go mod tidy -diff` in Go.
- Run the formatter in check mode, the linter and the tests as separate
  steps. A failure then names the step.
- The checks job holds no access token. Tests that need the cloud are
  not part of it.
- A newer push to a pull request cancels the run for the older one.
- Pin the uv and CLI versions, and pin every action that GitHub doesn't publish
  to a commit SHA with its version in a comment.

## Deploys

- Deploy only commits on the main branch, and only after the checks pass on
  the same commit. Make the deploy job need the checks job.
- One deploy runs at a time per stage, and a running deploy is never
  cancelled. The reference sets this with `concurrency`. When several
  deploys wait, GitHub runs the newest and drops the others.
- `lazycloud deploy` exits nonzero on failure, which fails the run. Don't wrap
  it in a retry.
- `--prune` deletes workloads the code no longer declares. Add it only
  after the person agrees, and only when the deploy names the whole app.
- The deploy doesn't set workload secrets. Workspaces share nothing, so
  each secret is set once per workspace. The `lazycloud` skill's secrets
  reference covers how.
- Each stage is a GitHub environment with its own token and
  `LAZYCLOUD_WORKSPACE`, limited to the branch or tags that deploy it. The
  workspace name decides where a deploy lands, because a token reaches every
  workspace of its account. A token per stage lets the person revoke one
  stage without stopping the other.

## The token

- `LAZYCLOUD_TOKEN` and `LAZYCLOUD_WORKSPACE` sign the CLI in. The job needs
  no `lazycloud login` step.
- A token acts as the person who made it, so it needs the care of a
  password. The person creates one in the dashboard under Settings, then
  Tokens, names it after the repository and gives it an expiry.
- The person stores it themselves with `gh secret set`, which asks for the
  value. Never ask them to paste a token to you, and never write one into a
  file, a command or a log.
- Store it as an environment secret, so only the deploy job can read it,
  and pass it to the deploy step alone.
- Never use `pull_request_target`, and never give a job that runs pull
  request code a secret. A pull request from a fork would read it.
- The workflow sets `permissions: contents: read`, and a job adds only what
  a step needs.
- Tell the person the date the token expires. Deploys fail with a sign-in
  error after it. Rotating is a new token, `gh secret set` again, then
  deleting the old token.

## Prove it

A workflow file that hasn't run is unproven.

1. Open a pull request and read the checks run: `gh pr checks --watch`.
2. Note the versions `lazycloud workload list --workspace <name>`
   prints before the first deploy.
3. After the merge or the tag, find the run with `gh run list --limit 1`
   and read it: `gh run watch <run-id> --exit-status`, and
   `gh run view <run-id> --log-failed` when it fails. With two stages, ask
   the person to cut the first staging tag.
4. Run `workload list` again and see new versions.

Say which of these you did not see pass.

## When a run fails

- A check fails in CI and passes locally. Run the exact command from the
  workflow. The usual causes are an uncommitted `uv.lock` or `go.sum`, a file
  that isn't tracked, and a test that depends on the machine.
- The deploy fails with a sign-in or workspace error. The token expired, the
  secret is missing from the environment, or `LAZYCLOUD_WORKSPACE` names a
  workspace the token can't reach.
- The deploy fails for another reason. Use the `lazycloud` skill's debugging
  reference.

## Rolling back

With two stages, cut a new tag on the last good commit. Production accepts
any commit that holds a staging tag, so an older one deploys again.

With one workspace, re-run the deploy job of the last good commit from the
Actions page. GitHub allows a re-run for 30 days.

Then revert the bad commit on the main branch, so the next deploy doesn't
bring it back.

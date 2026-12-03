# GitHub Actions

One workflow, `.github/workflows/ci.yml`, holds both jobs.

```yaml
name: CI

on:
  pull_request:
  push:
    branches: [main]

permissions:
  contents: read

concurrency:
  group: ci-${{ github.event.pull_request.number || github.run_id }}
  cancel-in-progress: true

jobs:
  checks:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
        with:
          persist-credentials: false
      - uses: astral-sh/setup-uv@c18668ad3cf93ea998bef934396af7bb5c839dc7 # v10.2.0
        with:
          version: "0.11.29"
      - run: uv sync --locked
      - run: uv run ruff format --check
      - run: uv run ruff check
      - run: uv run pytest

  deploy:
    needs: checks
    if: github.ref == 'refs/heads/main'
    runs-on: ubuntu-latest
    environment: production
    concurrency:
      group: deploy-production
      cancel-in-progress: false
    steps:
      - uses: actions/checkout@v7
        with:
          persist-credentials: false
      - uses: astral-sh/setup-uv@c18668ad3cf93ea998bef934396af7bb5c839dc7 # v10.2.0
        with:
          version: "0.11.29"
      - run: uv sync --locked
      - run: uv run lazycloud deploy app
        env:
          LAZYCLOUD_TOKEN: ${{ secrets.LAZYCLOUD_TOKEN }}
          LAZYCLOUD_WORKSPACE: ${{ vars.LAZYCLOUD_WORKSPACE }}
```

Change these to fit the project:

- `main`, where the main branch has another name.
- `app`, the module that holds the `App`.
- The check commands, to the ones the project runs locally.
- `version`, to what `uv --version` prints on the developer's machine.
- The action versions, to the current releases. Look up the commit SHA of
  the release tag instead of copying the one above.

uv reads the Python version from `.python-version` or `pyproject.toml`, so
the workflow doesn't name one.

## Set up the environment

The environment holds the token and the workspace name. Create it and set
the workspace:

```bash
gh api --method PUT "repos/{owner}/{repo}/environments/production"
gh variable set LAZYCLOUD_WORKSPACE --env production --body "<workspace-name>"
```

The person runs this one themselves. It asks for the token and shows
nothing:

```bash
gh secret set LAZYCLOUD_TOKEN --env production
```

Where the repository's plan has no environments, a project with one
workspace drops the `environment` line and the `--env` flags. The secret is
then readable by every job that names it, so keep it out of the checks job.
Two stages need environments, because the environment picks each stage's
workspace.

In the repository settings, limit the `production` environment to the main
branch, and require the `checks` job on the main branch so nothing merges
without it.

## Staging and production

With two workspaces a tag deploys, and a merge to the main branch runs only
the checks. Replace the triggers and the deploy job of the workflow above
with these:

```yaml
on:
  pull_request:
  push:
    branches: [main]
    tags: ["staging-*", "production-*"]
```

```yaml
  deploy:
    needs: checks
    if: github.ref_type == 'tag'
    runs-on: ubuntu-latest
    environment: ${{ startsWith(github.ref_name, 'production-') && 'production' || 'staging' }}
    concurrency:
      group: deploy-${{ startsWith(github.ref_name, 'production-') && 'production' || 'staging' }}
      cancel-in-progress: false
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0
          persist-credentials: false
      - name: Refuse a tag that skips a stage
        run: |
          git merge-base --is-ancestor "$GITHUB_SHA" origin/main
          if [[ "$GITHUB_REF_NAME" == production-* ]]; then
            test -n "$(git tag --points-at "$GITHUB_SHA" --list 'staging-*')"
          fi
      - uses: astral-sh/setup-uv@c18668ad3cf93ea998bef934396af7bb5c839dc7 # v10.2.0
        with:
          version: "0.11.29"
      - run: uv sync --locked
      - run: uv run lazycloud deploy app
        env:
          LAZYCLOUD_TOKEN: ${{ secrets.LAZYCLOUD_TOKEN }}
          LAZYCLOUD_WORKSPACE: ${{ vars.LAZYCLOUD_WORKSPACE }}
```

One job serves both stages. The tag's prefix picks the environment, and the
environment supplies that stage's token and workspace. `fetch-depth: 0`
fetches the main branch and the tags the guard step reads.

Create both environments as above, once with `staging` and once with
`production`, each with its own `LAZYCLOUD_TOKEN` and `LAZYCLOUD_WORKSPACE`.
In the repository settings, limit `staging` to tags that match `staging-*`
and `production` to tags that match `production-*`.

Cutting a staging tag from the main branch:

```bash
git fetch origin --tags
tag="staging-$(date +%F)"
git tag "$tag" origin/main
git push origin "$tag"
```

Cutting a production tag from the newest staging tag:

```bash
git fetch origin --tags
staged=$(git tag --list 'staging-*' --sort=-version:refname | head -n 1)
tag="production-$(date +%F)"
git tag "$tag" "$staged"
git push origin "$tag"
```

When today's tag exists, add `.2` to `tag`, then `.3`.

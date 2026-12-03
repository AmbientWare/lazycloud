# Project rules

## When to open a skill

- `lazycloud` before writing or changing anything that runs on LazyCloud,
  and when a deploy or a remote call fails or is slow.
- `structure` before adding or moving code, and when designing a feature.
- `fix` when something is broken, before changing any code.
- `tests` before touching a test.
- `writing` for everything a person reads, comments included.
- `commits` before committing, opening a pull request or cutting a version.
- `review` before opening a pull request or calling a change done.
- `cicd` before adding or changing a pipeline, and when a pipeline run
  fails.

## Tools

- uv owns Python and dependencies: `uv add`, `uv sync`, `uv run`. No
  `pip install`. Commit `uv.lock`.
- Ruff formats and lints: `uv run ruff format` and `uv run ruff check --fix`.
- pytest runs the tests: `uv run pytest`.
- `uv run lazycloud run` proves a change in the cloud before
  `uv run lazycloud deploy`.

## Structure

- One owner and one copy of each decision, state and value. Search before
  writing, and give repeated logic one home.
- Dependencies point one way: entry points call logic, logic calls storage
  and outside clients. A layer that would only forward is left out.
- Validate and parse at the boundary, once. Inside, trust the types.
- One module per outside system, and nothing else knows its details.
- A file has one responsibility and a function does one thing.
- A helper with one caller stays beside it. A shared helper lives with the
  subject it is about. No catch-all modules.
- A change that replaces a path deletes the old one. Nothing unused stays.
- Fix a bug where the wrong decision is made, then look for the same
  mistake elsewhere.

## Data and configuration

- Pydantic models at every boundary.
- Schema changes go through migrations. A migration that has run is frozen.
- Filter, sort and paginate in the database. Every list has a limit.
- Secret values never appear in code, logs, images or git. Code names a
  secret and the workspace holds its value.
- Read settings in one place. No module-level mutable state.

## Failure

- Never swallow an error. Catch one only to handle it or to add context.
- Tell "not found", "not allowed" and "broke" apart, in types and in HTTP
  status codes.
- Every call to an outside system has a timeout.
- Anything that can run twice gives the same result the second time.
- Log what happened and the IDs needed to find it. Never log a secret or a
  whole request body.

## Changes

- One purpose per change, small enough to review in one sitting.
- Run the formatter, the linter and the tests before every push. CI runs the
  same commands.
- Say what was not checked.

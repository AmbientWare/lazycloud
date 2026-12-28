# Python

`lazycloud` is the public SDK and CLI, and `runner` executes user code inside
containers. `lazycloud.contracts` and `lazycloud._shared` load in both.

- Python 3.11 is the oldest the SDK and runner support.
- A wire payload is a Pydantic model. API models are generated into
  `lazycloud.contracts.api`; write no second copy.
- The SDK holds no prices or platform policy; it fetches them from the API. An
  omitted value stays distinct from an explicit one.
- Every error a user can meet derives from `SdkError` and is defined in
  `lazycloud.exceptions`. Let `ApiError` and `ApiConnectionError` through;
  translate one only into a more exact error, such as
  `ArtifactNotFoundError`, and keep its cause.
- What the API answers in pages, the SDK returns as an iterator that reads the
  next page as it is needed. What it answers whole is a list.
- What a workload's options mean to a deploy is on its private `_definition`,
  so a workload shows a user only its own names.
- Arguments and results are encoded only by `lazycloud._invocation`, and
  progress goes through `lazycloud.terminal` and `lazycloud.progress`, never to
  stdout.
- What differs by language in the CLI lives in `programs` and `client_export`;
  commands and sessions never touch a language or a callable. A program's
  description can hold registry credentials: never print it or leave it on
  disk.
- An image's context and digest cover its manifests and declared local
  dependencies, not the project's own source. Refuse a dependency path outside
  the project root.
- Source sync always applies the baseline exclusions, secrets included, and
  never sends the project's own `.lazycloud/`, where a built program goes in
  the archive. Only public sync entry points create a missing
  `.lazycloudignore`; nothing else writes into source directories.
- Examples under `_examples` use only the public SDK and CLI and match the
  docs. `EXAMPLES.md` covers the catalog.
- The skills and rules `lazycloud stack` installs are the submodule
  `lazycloud/src/lazycloud/_guidance`. Edit them in its repository,
  `lazycloud-connector`, then move the pin.

## Runner

- From `lazycloud`, import only `_shared`: startup loads no API client, API
  models or terminal.
- A failed handler import or `on_start` hook reports `load_failed` with the
  user's error and exits. Never serve without initialized state.
- Concurrent attempts share one interpreter as threads, so an attempt's
  identity and output live in context variables, never process globals.

## Tests

- A fixture, factory or fake has one definition, in `tests` or the owning
  `conftest.py`. No test imports a helper from another test file.
- `conftest.py` isolates every test's environment. Do not work around it.

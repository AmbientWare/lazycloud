# Python test helpers

`python/tests` owns the helpers both packages' tests share: the fake API
server, API records, throwaway projects, CLI invocation, a scripted
terminal and waits for live tests. Package tests live beside their package.

- A fixture, factory or fake has one definition, here or in the owning
  `conftest.py`. No test imports a helper from another test file.
- Import no backend code.
- `python/conftest.py` gives every test its own `LAZYCLOUD_HOME`, clears
  inherited `LAZYCLOUD_` and `AWS_` variables and applies `env.test`. Do
  not work around it.
- `live.py` owns the `live` fixture: it points the SDK at the running
  platform named by `LAZYCLOUD_TEST_ENDPOINT`, `LAZYCLOUD_TEST_TOKEN` and
  `LAZYCLOUD_TEST_WORKSPACE` and skips without them. The `*_live.py` SDK
  tests and `acceptance/` both use it.

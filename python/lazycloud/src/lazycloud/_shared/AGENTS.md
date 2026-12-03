# Shared helpers

`_shared` owns the types and deterministic helpers that both the SDK and
the runner load.

- Import nothing from `lazycloud` except `lazycloud.contracts`, which itself
  imports nothing else from `lazycloud`. No SDK session behavior, clients or
  terminal output.
- API models are generated into `lazycloud.contracts.api`. Write no second
  Python copy of one.
- Hold no prices or platform policy; the SDK fetches them from the API.
  Client defaults cover authoring only, and an omitted value stays distinct
  from an explicit one.
- Resource and placement helpers describe what the SDK sends. They make no
  scheduling decision.

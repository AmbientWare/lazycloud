# Documentation

`docs/` owns the public documentation for the hosted SDK, CLI and
dashboard, written in Mintlify MDX.

- Keep `docs.json` navigation current. Each fact has one home; reuse
  snippets and delete obsolete pages instead of keeping aliases.
- Document current public workflows. No operator installation guides,
  internal environment variables or wire identifiers.
- Examples run as written and match the typed configuration. Say which code
  runs locally and which remotely, and use public resource types such as
  `GpuType`.
- Name secret variables without values. Do not repeat frontmatter in the
  body.
- One job per page. Say what each thing is for and when it fits; use the
  imperative only for setup steps and CLI syntax.

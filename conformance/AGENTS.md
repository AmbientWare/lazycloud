# Conformance

One table, `cases.json`, says what every SDK must do. `test.sh` runs it.

- A behavior every SDK has is a row here, and the SDKs' own tests keep only
  what is particular to a language. When a row covers a test, delete the test.
- A row holds one expected answer. When languages answer differently, one of
  them is wrong; never give a row an answer per language.
- Mark a new SDK operation `x-lazycloud-sdk` in `contracts/openapi.yaml` in the
  change that adds it, with the row that reaches it. A platform run fails when
  a language never got an answer from a marked operation.
- A public name or argument of an SDK is in `names.json` first; one only a
  language has is in `only`, with its reason.
- Laptop parts run at the same time against one workspace, so a part leaves
  nothing behind that another reads.
- A new language is a directory like `python/` and `go/` and its entry in
  `languages.json`; the rows then say what is missing. No row says that `tick`
  is on a cron schedule, that a container waits while `crash_on_load` lies
  beside the app and then crashes, that the word `hello` appears once in the
  app, or that the SDK names itself `lazycloud-<language>` in its User-Agent.
- The real platform runs only the rows with `containers`; a laptop runs the rest. An
  operation only container rows reach is listed in `needContainers`.

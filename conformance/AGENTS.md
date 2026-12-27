# Conformance

One table, `cases.json`, says what every SDK must do. `test.sh` runs it for one
language or all of them, `--platform` with the rows that start containers.

- A behavior every SDK has is a row here, and the SDKs' own tests keep only
  what is particular to a language. When a row covers a test, delete the test.
- A row holds one expected answer. When languages answer differently, one of
  them is wrong; never give a row an answer per language.
- A platform run also fails when a language never got an answer from an
  operation marked `x-lazycloud-sdk` in `contracts/openapi.yaml`. Mark a new SDK
  operation in the change that adds it, with the row that reaches it.
- A laptop part leaves nothing behind that another part reads: parts run at
  the same time against one workspace.

## Adding a language

Once `internal/runtimes` and the contract's `Runtime` name it, a language is its
directory here and one entry in `languages.json`: `laptop` is the command that
runs a directory's program outside a container, `program` where the source
archive holds a compiled one, `links` the repository's directories its
programs reach by a relative path, and `image` what its workloads' images say
that no other language's do. The rows then say what is missing. The
directory holds:

- `app.*`, one file with the app `conformance` and the workloads the rows name.
  Two things no row says: `tick` is on a cron schedule, and in a container the
  file, when `crash_on_load` lies beside it, waits until that file is gone and
  then crashes. The word `hello` is in it once, as the greeting of `greet`: the
  platform run edits it there to see a preview follow.
- The laptop program, which takes the name of a part and prints its answer as
  JSON. Beside the parts of the rows it has `previewed`, a request to `greet`
  that a running preview answers, and two that `test_deploy.py` runs:
  `docker SANDBOX`, the operations behind the commands there, and
  `synced CONTAINER DIRECTORY`, which follows the container with the directory
  synced into it and prints whether that ended well.
- `options/`, an app that sets every option of the contract as `options.json`
  records it.
- `refused/`, an app with the one definition `CONFORMANCE_REFUSED` names, a key
  of the `refused` row.
- `_exported/`, a laptop program that calls the packages `lazycloud app export`
  writes beside it for `conformance`, with the web app `site` described by
  `site.json`, and for `conformance_reference`.

The SDK names itself `lazycloud-<language>` in its User-Agent, which is how the
harness knows its calls from the CLI's.

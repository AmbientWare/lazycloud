# Examples

Complete projects a user downloads with the CLI, in Python and Go. `image-studio` and
`lora-fine-tune` are Python only, because the model libraries they use are. The
[Examples guides](https://docs.lazycloud.dev/examples) walk through them, and
[`lazycloud example`](https://docs.lazycloud.dev/cli/scaffolding) lists and downloads
them.

## Layout

```text
examples/
  <example>/
    example.json    what the example is, for `lazycloud example list`
    python/         its Python project
    go/             its Go project
    shared/         files every language's project has, at the same path
  shared/
    python/         files every Python project has
    go/             files every Go project has
```

The folder's name is the example's name. A download is the language's folder with
both kinds of shared files added, so a file that is the same in two projects has
one copy here. The CLI refuses a project with its own copy of a shared file.

`python/lazycloud/src/lazycloud/_examples` links here, which is how the projects
ship inside the CLI's package. Adding a folder adds an example or a language to one.

Code samples have four homes, and none repeats another: a whole project is here, a
snippet that explains one feature is on its page in [docs/](../docs), a sample of one
function or type is in the SDK beside it, and the homepage's are in
[web/src/routes/-marketing/samples](../web/src/routes/-marketing/samples).

## Write one

An example uses only the public SDK and CLI, the way the docs describe them.

Every language of an example builds the same thing, with the same workloads,
stored data and result, and the same `lazycloud` commands. The file that defines
the app sits in the project's root and is named `app`, so `lazycloud deploy`
finds it. Programs the reader starts, such as `configure`, sit beside it.

Each [language](../python/lazycloud/src/lazycloud/programs/languages.py) records the
file that names its SDK, and how that file names a version. The CLI uses it to pin a
download to the installed SDK version.

Each project has its own README. Do not add credentials, environments or lockfiles:
users generate and commit their own `uv.lock` or `go.sum` after downloading.

A Python project has a `pyproject.toml`. List `"lazycloud-client"` once, unpinned, in
the `dev` dependency group; `Image.from_uv` leaves the group out of remote images. Put
each workload's remote dependencies in its own dependency group and build its image
with `Image.from_uv(".", groups=[...])`.

A Go project is one module whose root is the main package. Its `go.mod` lists only
direct requirements, with `github.com/AmbientWare/lazycloud-go v0.0.0` for the SDK.
Never commit a `replace` line.

Guides quote project files with the languages side by side in a `<CodeGroup>`.
Title each block `Python` or `Go`, so a reader's choice carries over, and start it
with the file's path in a comment, such as `# company_site/web.py` or
`// app.go`. A project in one language, or a shared file, has its path as the title.
A test fails when a quoted block differs from the shipped file or names none.

Deleting a directory drops the example from the next SDK release. Change the
guide in the same commit as its project. Downloads already made are the
user's own copies.

## Check a change

From the repository root, download the real project into a temporary directory:

```bash
uv run lazycloud example download my-example --output /tmp/my-example
```

To build a Go project against the SDK in this checkout, run
`go mod edit -replace=github.com/AmbientWare/lazycloud-go=<checkout>/go` in the
download, then `go mod tidy`.

Run its imports and guide commands from that directory. A source checkout can
hide missing assets, so check the catalog from a wheel built from the sdist.

The [tests](../python/lazycloud/tests/examples) import every Python project, compile
every Go one and compare the workloads each README command names, so they need Go on
your path. A live run leaves resources behind; each guide's cleanup section removes
them.

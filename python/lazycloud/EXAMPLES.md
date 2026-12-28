# Download an example

Users get complete projects through the public CLI:

```bash
uv tool install lazycloud-client
lazycloud example list
lazycloud example download image-studio
cd image-studio
uv sync
lazycloud stack init
lazycloud login
uv run python configure.py
lazycloud deploy
```

Most examples also come in Go:

```bash
lazycloud example list --language go
lazycloud example download company-site --language go
cd company-site
go mod tidy
lazycloud stack init
lazycloud login
go run . configure
lazycloud deploy
```

Without `--language` a download is the Python project. Downloads need no
repository access. Each README covers setup, results and
cleanup, and the [public guides](https://docs.lazycloud.dev/examples) walk
through the code.

## Maintain the catalog

Sources live in [the SDK's example assets](src/lazycloud/_examples), one
directory per example: `example.json`, and one complete project per language in
a directory named after it, such as `python/` or `go/`. The CLI reads them as
package resources, so adding a directory adds an example or a language to one.
Every language of an example builds the same thing, with the same workloads,
stored data and result, and the same `lazycloud` commands. The file that defines
the app sits in the project's root and is named `app`, so `lazycloud deploy`
finds it. Programs the reader starts, such as `configure`, sit beside it.

Each [language](src/lazycloud/programs/languages.py) records the file that names
its SDK, and how that file names a version. The CLI uses it to pin a download to
the installed SDK version.

To add an example, create one directory with metadata:

```json
{
  "name": "my-example",
  "description": "Describe the result users get."
}
```

Put all source, assets, a README and a `.gitignore` in each project. Do not add
credentials, environments or lockfiles: users generate and commit their own
`uv.lock` or `go.sum` after downloading.

A Python project has a `pyproject.toml` and a `.python-version`. List
`"lazycloud-client"` once, unpinned, in the `dev` dependency group;
`Image.from_uv` leaves the group out of remote images. Put each workload's
remote dependencies in its own dependency group and build its image with
`Image.from_uv(".", groups=[...])`.

A Go project is one module whose root is the main package. Its `go.mod` lists only direct requirements, with
`github.com/AmbientWare/lazycloud-go v0.0.0` for the SDK. Never commit a
`replace` line.

Guides quote project files with the languages side by side in a `<CodeGroup>`.
Title each block `Python` or `Go`, so a reader's choice carries over, and start it
with the file's path in a comment, such as `# company_site/web.py` or
`// app.go`. A project in one language titles its blocks with the path instead.
`tests/examples/test_example_docs.py` fails when a quoted block differs from the
shipped file or names none.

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

Example tests live in [tests/examples](tests/examples). They import every Python
project, compile every Go one and compare the workloads each README command names,
so they need Go on your path. A live run leaves
resources behind; each guide's cleanup section removes them.

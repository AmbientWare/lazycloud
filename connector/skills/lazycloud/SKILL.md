---
name: lazycloud
description: Run Python and Go code in the cloud with LazyCloud - functions on CPUs and GPUs, HTTP APIs, scheduled jobs, web apps and servers. Use when the person wants code run, deployed or hosted, before writing or changing LazyCloud code, and when a deploy or a remote call fails or is slow.
metadata:
  managed-by: lazycloud stack
---

# LazyCloud

LazyCloud runs Python and Go code on cloud CPUs and GPUs. You write ordinary
functions and register each one on an app with its options, and the
`lazycloud` CLI runs it, deploys it and shows what happened. You can do all of
it yourself from the project's terminal: call a function on a GPU, put an API
or a web app on a URL, run a job on a timer, keep a server up, then read the
results and logs.

Use the language the project already has. The same program in each, saved as
`app.py` or `app.go`:

```python
from lazycloud import App

app = App("pages")


@app.function(memory="512Mi", timeout=120)
def count_words(text: str) -> int:
    return len(text.split())
```

```go
package main

import (
	"context"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

var app = lazycloud.NewApp("pages")

type CountInput struct {
	Text string `json:"text"`
}

var countWords = app.Function("count_words", func(ctx context.Context, in CountInput) (int, error) {
	return len(strings.Fields(in.Text)), nil
}, lazycloud.FunctionOptions{Memory: "512Mi", Timeout: 2 * time.Minute})

func main() { lazycloud.Main(nil, app) }
```

A Go handler takes a context and one struct, whose fields are the arguments.
Options and methods share their names, each in its language's case, so
`keep_warm` here is `KeepWarm` in Go, and `.spawn()` is `Spawn(ctx, in)`.
Times are seconds in Python and a `time.Duration` in Go. A Go option whose zero
value means something is a pointer, as in `Retries: new(0)`.

A workload's options are its whole definition. Nothing is set in a dashboard,
so a deploy makes the cloud match the code.

## The loop

1. `.local()` runs the function in your process for free. Its options don't
   apply.
2. `lazycloud run app:count_words "some text"` makes one real call in a cloud
   container, which proves those options.
3. `lazycloud serve app:NAME` keeps a preview up and syncs each saved file.
   Use it while editing an endpoint.
4. `lazycloud deploy` keeps everything in the file named `app` running. Add
   `--plan` to see what would change, and `--prune` to delete workloads the code no
   longer declares.

`app:count_words` is a file and the name a workload was registered with.
`billing.app:count_words` is one in the folder `billing`. Every command is the
same in both languages.

Add `--json` to `run` and `deploy` when you read the result yourself. Stdout
is one JSON document and a failure exits nonzero.

## Inspect and manage

| To | Run |
| --- | --- |
| See what is deployed | `lazycloud app list`, `app show NAME` |
| Pause, resume or delete an app | `lazycloud app pause`, `app resume`, `app delete` |
| Find a call and its result | `lazycloud task list`, `task show ID`, `task result ID` |
| Read logs | `lazycloud task logs ID`, `workload logs NAME` |
| See an endpoint's requests | `lazycloud request list --app APP`, `request logs ID` |
| Stop, start or delete one workload | `lazycloud workload stop NAME`, `workload start`, `workload delete` |
| Look at running containers | `lazycloud container list` |
| Move files in volumes | `lazycloud volume ls`, `cp`, `mv`, `rm` |
| List secret names | `lazycloud secret list` |

Commands that delete something or drop a connection ask first, and
fail where nobody can answer. Pass `--yes` only when the person agreed to that
deletion.

`--help` on any command lists its options. The other skills cover how to
structure, test, review and ship the project; this one covers LazyCloud
itself.

## Set up the project

Two things may be missing. Tell the person what you'd add, and add it once
they agree.

- The CLI: `uv tool install lazycloud-client` puts `lazycloud` on the path. One
  copy serves every project and both languages.
- The SDK: `uv add lazycloud-client` in a Python project, or
  `go get github.com/AmbientWare/lazycloud-go` in a Go module.

The CLI runs a Python program in the project's own environment, and compiles a
Go one with the `go` command, so Go has to be installed for that.

`lazycloud stack init` is optional and the person decides. It needs
no sign-in, adds the project rules to `AGENTS.md`, copies these skills into
`.agents/skills` and links them from `.claude/skills`, so every agent on the
project follows them. Where the project's `AGENTS.md` has no LazyCloud
rules, say what the command changes and offer it. Run it only after the
person says yes, and carry on without it when they say no.

## Signing in

- `lazycloud workspace list` shows whether this machine is signed in.
- When it isn't, run `lazycloud login` yourself, in the background
  where your shell would block on it. It prints a link and a code and waits.
  Give the person both, and carry on once the command exits. The sign-in
  then covers every project on the machine.
- Never ask the person for a token or a password, and never read one from
  their files.
- CI and cloud environments have no browser. There the sign-in is
  `LAZYCLOUD_TOKEN` and `LAZYCLOUD_WORKSPACE`, which the person sets.

## Pick the workload

| Need | Use |
| --- | --- |
| Background work, batch jobs, GPU tasks | `app.function` |
| The same on a timer, in UTC | its `cron` option |
| One HTTP route backed by a function | `app.endpoint` |
| A whole web app, or streaming | `app.web`: FastAPI or Starlette in Python, any `http.Handler` in Go |
| WebSocket messages | `app.realtime` |
| A server command you already have | `app.pod` |
| A container a person works in over SSH | `app.devbox` |
| A container your code drives | `app.sandbox` |

## Defaults that surprise

- A workload runs one container, one call at a time, until it has an
  `Autoscaler` or `concurrency`. A `.map()` runs its inputs one after
  another.
- `max_pending_tasks` is small, and `.map()` submits every input at once.
- Functions retry, so one call can run several times. Endpoints don't.
- A function's timeout is long and an endpoint's is short.
- A scheduled run passes no arguments. A deploy refuses a `cron` function with
  a parameter that has no default.
- A pod starts on its first connection, not at deploy. `keep_warm` of -1 keeps
  one up.
- App names take lowercase letters, digits and underscores, never hyphens.
- A datetime argument needs an offset.
- CPU and memory start tiny. Set both for real work.
- Capacity is preemptible. A reclaimed call starts over.
- Endpoints need an access token unless `authorized` is off.
- Arguments and results have a size cap.

The current numbers are in
`https://docs.lazycloud.dev/concepts/resources.md`.

## Rules

- The CLI loads your program on your machine to read its apps, and each
  container loads it again. Keep work out of module level in Python, and out of
  package variables and `init` in Go.
- Load models and open clients in `on_start`, once per container, not in the
  function body.
- Your code travels by source sync, so editing it never rebuilds the image.
  The image holds the system tools it runs.
- Python packages go in the image too: `Image.from_uv(".")` installs exactly
  what `uv.lock` pins. Import a package that only exists in the image inside
  the function.
- A Go image takes Python too, for a script the workload starts:
  `Image{PythonVersion: "3.12", PythonPackages: []string{"httpx"}}`.
- Go packages are compiled into the program, without cgo. Pass the handler's
  `ctx` to everything it calls. Where one process serves several calls, as an
  endpoint does, log to `lazycloud.Output(ctx)` or `slog.InfoContext(ctx, ...)`
  so each line reaches its own call.
- Staging and production are separate workspaces. `LAZYCLOUD_WORKSPACE`
  picks one in CI.

## Read before you write

| Task | Reference |
| --- | --- |
| Storing data | [storage](references/storage.md) |
| Credentials and configuration | [secrets](references/secrets.md) |
| Fan-out and scaling | [scaling](references/scaling.md) |
| HTTP APIs | [apis](references/apis.md) |
| Timeouts and retries | [reliability](references/reliability.md) |
| Something failed or is slow | [debugging](references/debugging.md) |

`lazycloud example list` names complete projects in Python and Go to start from or
copy a pattern from, and links to their source.

Option names and everything else are in the docs. Any page reads as Markdown
with `.md` appended, for example
`https://docs.lazycloud.dev/concepts/resources.md`, and
`https://docs.lazycloud.dev/llms.txt` lists every page. Check an option there
before using one you haven't seen in this skill.

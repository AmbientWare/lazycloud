# LazyCloud skills

LazyCloud runs Python and Go code on cloud CPUs and GPUs. This plugin gives a
coding agent the skills for building on it: writing functions, endpoints and
apps, running and deploying them with the `lazycloud` CLI, reading logs, and
shipping through CI.

It holds skills only: plain Markdown the agent reads when a task calls for
one. Nothing in this repository runs on your machine or connects to a server.

## What it changes in your project

Installing the plugin changes nothing in your files. Three things do, and the
agent asks you before each:

- `uv tool install lazycloud-client` installs the `lazycloud` CLI on your
  machine, once for every project.
- `uv add lazycloud-client` or `go get github.com/AmbientWare/lazycloud-go`
  adds the SDK to the project's dependencies.
- `lazycloud stack init` adds LazyCloud's rules (`stack/rules.md`) to the
  project's `AGENTS.md`, copies these skills into `.agents/skills` and links
  them from `.claude/skills`. It is optional.

## Install

Claude Code and the Claude desktop app:

```bash
claude plugin marketplace add AmbientWare/lazycloud-connector
claude plugin install lazycloud@lazycloud
```

Codex:

```bash
codex plugin marketplace add AmbientWare/lazycloud-connector
codex plugin add lazycloud@lazycloud
```

## Where it works

The skills drive the `lazycloud` CLI, so the agent needs a terminal.

- On your machine (the desktop app, Claude Code, Codex, an editor's agent):
  install the CLI with `uv tool install lazycloud-client`, then run
  `lazycloud login` once. It opens your browser and keeps the machine
  signed in. A Go project also needs Go installed.
- In a cloud environment: allow outbound access to `lazycloud.dev`,
  `*.lazycloud.dev` and `*.amazonaws.com` (source uploads), and give the
  environment `LAZYCLOUD_TOKEN` and `LAZYCLOUD_WORKSPACE`. Create the token in
  the dashboard under Settings, then Tokens.
- A chat with no terminal cannot run the CLI, so the skills do nothing there.

## Data it sends

The skills send nothing. The CLI they tell the agent to run talks to
`https://lazycloud.dev` with your sign-in: it uploads the project's source on
a deploy and reads results and logs. See the
[privacy policy](https://lazycloud.dev/legal/privacy).

## Skills

| Skill | When the agent opens it |
| --- | --- |
| `lazycloud` | Before writing or changing anything that runs on LazyCloud, and when a deploy or call fails. |
| `structure` | Before adding or moving code, and when designing a feature. |
| `fix` | When something is broken, before changing code. |
| `tests` | Before touching a test. |
| `design` | Before building or changing anything a person sees. |
| `writing` | For everything a person reads. |
| `commits` | Before committing, opening a pull request or cutting a version. |
| `review` | Before opening a pull request or calling a change done. |
| `cicd` | Before adding or changing a pipeline, and when a run fails. |

## Releases and support

LazyCloud publishes this repository with each release, under that release's
version, so it takes no pull requests. Send questions and problems to
support@lazycloud.dev.

## License

MIT. The `structure`, `fix`, `tests`, `writing` and `review` skills adapt text
from [pstack](https://github.com/cursor/plugins/tree/main/pstack) under the
license in `THIRD_PARTY_NOTICES.md`.

Docs: https://docs.lazycloud.dev/getting-started/agents

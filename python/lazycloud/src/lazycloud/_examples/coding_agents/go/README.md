# Coding agents

A devbox where you work with Claude Code or Codex over SSH. A GitHub webhook
that hands each issue labeled `agent` to Claude Code in its own sandbox, runs
your tests and opens a pull request. A nightly eval that scores the agent on
five small tasks in parallel sandboxes and logs the pass rate and cost.

Set `Repository` in `internal/settings/settings.go`. Then, with Go 1.27 or
newer installed, run these commands from this downloaded project directory:

```bash
go mod tidy
lazycloud stack init
lazycloud login
go run . configure
lazycloud deploy .
go run . snapshot
```

`configure` stores an Anthropic API key, a GitHub token and a webhook secret
as workspace secrets. Deploy prints the webhook URL; add `<url>/github` as a
webhook on the repository, with content type `application/json`, the same
secret, and the Issues event. `snapshot` clones the repository, runs
`SetupCommand`, and saves the result as the image issue sandboxes start from.

Label an issue `agent` and a pull request follows. Connect to the devbox with
`lazycloud devbox agent-box ssh`. Run the eval now with
`lazycloud run .:nightly-eval`.

Stop the schedule with `lazycloud deployment stop nightly-eval`. Delete the
app, the `agent-box` disk and the three secrets when you no longer need them.
`go run . delete-state` deletes the `coding-agents` map.

[Full guide](https://docs.lazycloud.dev/examples/coding-agents)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`go.mod` pins the SDK version that supplied this example, and `go mod tidy`
writes the checksum of every dependency to `go.sum`. Commit both files with
your code.

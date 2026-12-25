# Run a Go function on remote compute.

With Go 1.27 or newer installed, run these commands from this downloaded
project directory:

```bash
go mod tidy
lazycloud stack init
lazycloud login
go run .
lazycloud run .:hello LazyCloud
lazycloud deploy .
```

`go run .` calls `hello` locally, then in the cloud.
`lazycloud run` makes only the cloud call, showing progress and logs before it
prints `hello LazyCloud`. `lazycloud deploy` puts `hello` and the `greet`
endpoint in the cloud and prints the endpoint URL. The resource settings live
in `main.go`.

[Full guide](https://docs.lazycloud.dev/getting-started/quickstart)

## Keep your project reproducible

`stack init` writes agent skills to `.agents/skills` and a rules section to
`AGENTS.md`. Commit them with your code.

`go.mod` pins the SDK version that supplied this example, and `go mod tidy`
writes the checksum of every dependency to `go.sum`. Commit both files with
your code.

Keep credentials out of source control. Downloading and building the project
creates no cloud resources. Running or deploying workloads can incur charges.
Inspect CLI logs when a run fails.

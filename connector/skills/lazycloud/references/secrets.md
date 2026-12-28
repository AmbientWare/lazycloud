# Secrets and configuration

Code names a secret. The workspace holds its value. Only a workload that
lists the secret receives it, as an environment variable.

```python
@app.function(secrets=["SERVICE_API_KEY"])
def fetch_status(url: str) -> str:
    token = os.environ["SERVICE_API_KEY"]
    ...
```

```go
var fetchStatus = app.Function("fetch_status", func(ctx context.Context, in StatusInput) (string, error) {
	token := os.Getenv("SERVICE_API_KEY")
	...
}, lazycloud.FunctionOptions{Secrets: []string{"SERVICE_API_KEY"}})
```

The person sets the value once per workspace, from their own terminal or a CI
job, with the value already in an environment variable:

```bash
lazycloud secret create SERVICE_API_KEY "$SERVICE_API_KEY"
```

`Secret("SERVICE_API_KEY").set(value)` does it from code.

## Rules

- A secret value never appears in code, a default argument, `env`, an
  image, a log line, a commit or a chat message. Ask the person to set it
  themselves instead of pasting a key to you.
- List a secret only on the workloads that use it.
- Never print or return a secret.
- Rotating is `lazycloud secret update` with a new value, then redeploying so
  new containers get it.
- Build-time credentials are the image's own `secrets`, which stay out of the image
  and its history.
- A private registry signs in through the image's `credentials`, which name the
  variables that hold its sign-in where the deploy runs.
- `.env` never uploads. Don't work around that by renaming it.
- Plain settings that aren't secret go in the `env` option. Values that differ
  between staging and production go in secrets or volumes, because each
  workspace has its own.
- Read the environment in one settings module. `.local()` gets no secrets, so
  that module is also where a local value comes from.

Docs: `https://docs.lazycloud.dev/concepts/secrets.md`.

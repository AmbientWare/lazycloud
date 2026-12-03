# Secrets and configuration

Code names a secret. The workspace holds its value. Only a workload that
lists the secret receives it, as an environment variable.

```python
import os

from lazycloud import App, Secret

app = App("service_client")
api_key = Secret("SERVICE_API_KEY")


@app.function(secrets=[api_key.name])
def fetch_status(url: str) -> str:
    token = os.environ[api_key.name]
    ...
```

The value is set once, from a script that asks for it:

```python
from getpass import getpass

from service import api_key

if __name__ == "__main__":
    api_key.set(getpass("Service API key: "))
```

In CI the same script reads the value from the CI secret store.
`uv run lazycloud secret --help` lists the terminal commands.

## Rules

- A secret value never appears in code, a default argument, `env=`, an
  image, a log line, a commit or a chat message. Ask the person to run the
  setup script themselves instead of pasting a key to you.
- List a secret only on the workloads that use it.
- Never print or return a secret. The record `set()` returns contains the
  value, so don't log it either.
- Rotating is setting a new value, then redeploying so new containers get it.
- Build-time credentials go through `Image.with_secrets([...])`, which keeps
  them out of the image and its history.
- A private registry reads its credentials from named environment variables
  on your machine, through `credentials=[...]`.
- `.env` never uploads. Don't work around that by renaming it.
- Plain settings that aren't secret go in `env={...}` on the decorator.
  Values that differ between staging and production go in secrets or
  volumes, because each workspace has its own.
- Read `os.environ` in one settings module. `.local()` gets no secrets, so
  that module is also where a local value comes from.

Docs: `https://docs.lazycloud.dev/concepts/secrets.md`.

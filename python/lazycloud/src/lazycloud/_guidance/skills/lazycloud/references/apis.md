# APIs

## One route

```python
from lazycloud import App
from pydantic import BaseModel

app = App("page_stats")


class AnalysisStarted(BaseModel):
    task_id: str


@app.endpoint(name="analyze", route="/analyze", methods=["POST"])
def analyze(url: str) -> AnalysisStarted:
    call = analyze_page.spawn(url)
    return AnalysisStarted(task_id=call.task_id)
```

The JSON body maps to the function's arguments, and the returned model is
both the response and the schema typed clients use.

## Rules

- Return a Pydantic model, never a bare dict. Name `methods` explicitly.
- Answer fast. Work longer than a few seconds goes to a function with
  `.spawn()`, and the endpoint returns the task ID. The caller collects the
  result with the task ID or a `callback_url`. A request that outlives
  `timeout_seconds` fails.
- Keep the token requirement. `authorized=False` makes the URL public, so
  use it only when your own code checks who is calling, as a webhook
  receiver does by verifying a signature.
- Validate at the edge. Typed arguments reject bad input before your code
  runs. Check sizes and ranges too.
- Use status codes that mean what happened, and 5xx only for our failure.
- Paginate every list, and take a limit with a maximum.
- A write that a client may retry takes an idempotency key, or is keyed on
  its input so the second call changes nothing.
- An endpoint calls the logic that owns the feature. It holds no queries and no
  business rules.
- Several routes, middleware or streaming mean a FastAPI app under
  `app.asgi(...)`. An endpoint that returns a generator sends it as one
  body, not as a stream.

## FastAPI

```python
from fastapi import FastAPI
from lazycloud import App, Image

app = App("web_app")
api = FastAPI()

service = app.asgi(name="service", image=Image().add_python_packages(["fastapi"]))(api)
```

Assign the FastAPI app to a module-level name before wrapping it. An app
built inline fails at import in the container. FastAPI must also be
installed locally (`uv add fastapi`), because the CLI imports the file.
ASGI options are `concurrent_requests` and `keep_warm_seconds` where an
endpoint has `concurrency` and `keep_warm`.

## Load

An endpoint starts as one process serving one request at a time. Past
`max_pending_tasks`, callers get `429`. Set `workers`,
`concurrency` and an `Autoscaler` before real traffic. See
[scaling](scaling.md).

## Callers

- The same project: `analyze.request(url)`. It uses the `lazycloud login`
  sign-in.
- Another project: `uv run lazycloud app export page_stats` writes a typed
  client package. Export again after a contract change.
- Anything else: HTTPS with `Authorization: Bearer <access token>`.

## Callbacks

`callback_url` posts task events to your receiver. Verify
`X-Task-Signature` before trusting one, and drop repeats by
`Idempotency-Key`.

Docs: `https://docs.lazycloud.dev/concepts/endpoints.md`,
`/concepts/streaming.md`, `/concepts/apps.md`,
`/concepts/tasks-and-logs.md`.

# APIs

## One route

```python
class AnalysisStarted(BaseModel):
    task_id: str


@app.endpoint(name="analyze", route="/analyze", methods=["POST"])
def analyze(url: str) -> AnalysisStarted:
    call = analyze_page.spawn(url)
    return AnalysisStarted(task_id=call.id)
```

```go
type AnalysisStarted struct {
	TaskID string `json:"task_id"`
}

var analyze = app.Endpoint("analyze", func(ctx context.Context, in PageInput) (AnalysisStarted, error) {
	call, err := analyzePage.Spawn(ctx, in)
	if err != nil {
		return AnalysisStarted{}, err
	}
	return AnalysisStarted{TaskID: call.ID()}, nil
}, lazycloud.EndpointOptions{Route: "/analyze", Methods: []string{"POST"}})
```

The JSON body maps to the function's arguments, and the returned type is
both the response and the schema typed clients use.

## Rules

- Return a declared type, a Pydantic model or a struct, never a bare dict or
  map. Name `methods` explicitly.
- Answer fast. Work longer than a few seconds goes to a function with
  `.spawn()`, and the endpoint returns the task ID. The caller collects the
  result with the task ID or a `callback_url`. A request past the endpoint's
  timeout, at most 120 seconds, gets `503`, whether its handler was still
  running or it found no free slot. A handler that fails answers `500`.
- Keep the token requirement. Turning `authorized` off makes the URL public,
  so do it only when your own code checks who is calling, as a webhook
  receiver does by verifying a signature.
- Validate at the edge. Typed arguments reject bad input before your code
  runs. Check sizes and ranges too.
- Use status codes that mean what happened, and 5xx only for our failure. Set
  one with `lazycloud.Reply`, such as `Reply(body, status_code=404)` in Python.
- Paginate every list, and take a limit with a maximum.
- A write that a client may retry takes an idempotency key, or is keyed on
  its input so the second call changes nothing.
- An endpoint calls the logic that owns the feature. It holds no queries and no
  business rules.
- Several routes, middleware or streaming mean a whole web app. An endpoint
  sends one body when its function ends.

## Web apps

```python
api = FastAPI()
service = app.web("service", image=Image(python_packages=["fastapi"]))(api)
```

```go
var service = app.Web("service", routes(), lazycloud.WebOptions{}) // routes returns an http.Handler
```

In Python, assign the FastAPI app to a module-level name before wrapping it. An
app built inline fails at import in the container. FastAPI must also be
installed locally (`uv add fastapi`), because the CLI imports the file.

## Load

An endpoint starts as one process serving one request at a time. Past
`max_pending_tasks`, callers get `429`. Set `workers`,
`concurrency` and an `Autoscaler` before real traffic. See
[scaling](scaling.md).

## Callers

- The same project: `analyze.request(url)` in Python and
  `analyze.Request(ctx, in)` in Go. It uses the `lazycloud login` sign-in.
- Another project: `lazycloud app export page_stats` writes a typed Python
  client, and `--language go` a Go one. Either calls an app written in either.
  Export again when a workload's inputs or result change.
- One function of another app, without an export:
  `lookup("page_stats", "analyze_page", returns=PageStats)` in Python and
  `lazycloud.Lookup[PageInput, PageStats]("page_stats", "analyze_page")` in Go.
- Anything else: HTTPS with `Authorization: Bearer <access token>`.

## Callbacks

`callback_url` posts task events to your receiver. Verify
`X-Task-Signature` before trusting one, and drop repeats by
`Idempotency-Key`.

Docs: `https://docs.lazycloud.dev/concepts/endpoints.md`,
`/concepts/streaming.md`, `/concepts/apps.md`,
`/concepts/tasks-and-logs.md`.

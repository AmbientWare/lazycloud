import type { LanguageSamples } from "./sample";

export const pythonSamples: LanguageSamples = {
  shop: {
    file: "app.py",
    code: `from lazycloud import App

app = App("shop")

@app.endpoint(route="/orders")
def create_order(item: str, quantity: int) -> dict:
    return {"item": item, "quantity": quantity}

@app.function(retries=3)
def send_receipt(order_id: str) -> None:
    email_receipt(order_id)

@app.function(cron="0 9 * * 1")
def weekly_report() -> None:
    send(totals(last_week()))`,
  },
  workloads: {
    apis: {
      file: "api.py",
      code: `@app.endpoint(route="/count")
def count_words(text):
    words = text.split()
    return {"words": len(words)}`,
      focusLine: 4,
      variables: [
        ["text", '"hello cloud"'],
        ["words", '["hello", "cloud"]'],
      ],
      resultType: "dict",
      result: '{"words": 2}',
      deployed: '{"words": 2}',
    },
    functions: {
      file: "sales.py",
      code: `@app.function(cpu=1)
def total_sales(amounts):
    return sum(amounts)`,
      focusLine: 3,
      resultType: "int",
      result: "440",
      deployed: "440",
    },
    sandboxes: {
      file: "agent.py",
      code: `workspace = app.sandbox(
    name="workspace",
    cpu=2, memory="2Gi",
)`,
      focusLine: 3,
      files: ["app.py", "tests/test_app.py"],
      tests: {
        command: "pytest tests/",
        runs: [
          ["test_api.py", "·····"],
          ["test_auth.py", "···"],
        ],
      },
      project: ["app/", "tests/", "pyproject.toml"],
      process: "python",
      resultType: "pytest",
      result: "8 passed",
      deployed: "8 passed",
    },
    services: {
      file: "web.py",
      code: `api = FastAPI()
api.add_api_route("/orders", list_orders)
api.add_api_route("/orders/{id}", get_order)
api.add_api_route("/status", status)

web = app.asgi(name="web")(api)`,
      focusLine: 3,
      kind: "ASGI",
      resultType: "GET /orders/7",
      result: "200 OK",
      deployed: "FastAPI",
    },
    pods: {
      file: "server.py",
      code: `web = app.pod(
    image=Image(base_image="nginx:1.29"),
    command=["nginx", "-g", "daemon off;"],
    ports={"http": 80},
    authorized=True)`,
      focusLine: 4,
      resultType: "HTTP :80",
      result: "200 OK",
      deployed: "Running",
    },
    schedules: {
      file: "jobs.py",
      code: `@app.function(cron="0 2 * * *")
def heartbeat():
    return "ok"`,
      focusLine: 3,
      resultType: "str",
      result: '"ok"',
      deployed: '"ok"',
    },
  },
  typedClient: {
    source: {
      file: "app.py",
      code: `from lazycloud import App
from pydantic import BaseModel

app = App("review_app")

class Review(BaseModel):
    summary: str
    risks: list[str]

@app.endpoint(route="/review")
def review_patch(diff: str) -> Review:
    added = [
        line
        for line in diff.splitlines()
        if line.startswith("+") and not line.startswith("+++")
    ]
    risks = []
    if any("TODO" in line for line in added):
        risks.append("Review added TODOs")
    return Review(summary=f"{len(added)} added lines", risks=risks)

@app.function(retries=3)
def run_checks(commit_sha: str) -> dict[str, bool]:
    hex_only = all(c in "0123456789abcdef" for c in commit_sha)
    return {"valid_commit_sha": len(commit_sha) == 40 and hex_only}`,
    },
    path: "lazycloud_clients/review_app",
    version: "v_84bd1a7c20f3",
    files: ["v_84bd1a7c20f3/", "py.typed", "lazycloud-clients.lock.json"],
    symbols: [
      { name: "review_patch.Review", kind: "model", signature: "summary: str · risks: list[str]" },
      { name: "review_patch.request", kind: "endpoint", signature: "(diff: str) -> Review" },
      { name: "review_patch.async_request", kind: "endpoint", signature: "(diff: str) -> Review" },
      {
        name: "run_checks.remote",
        kind: "function",
        signature: "(commit_sha: str) -> dict[str, bool]",
      },
    ],
    caller: {
      file: "release.py",
      manifest: "pyproject.toml",
      toolchain: "python 3.12",
      lines: {
        before: ["from lazycloud_clients import review_app"],
        call: { typed: "review = review_app.review_patch.", accepted: "request(diff=patch)" },
        between: [],
        readsField: "risks = review.risks",
        after: [
          "checks = review_app.run_checks.remote(commit_sha=sha)",
          "passed = all(checks.values())",
        ],
      },
      completion: {
        owner: "review_app.review_patch",
        members: [
          { badge: "def", name: "request", signature: "(diff: str) -> Review" },
          { badge: "async", name: "async_request", signature: "(diff: str) -> Review" },
        ],
      },
      returned: {
        declaration: "review: Review",
        fields: [
          { name: "summary", signature: "summary: str" },
          { name: "risks", signature: "risks: list[str]" },
        ],
        read: "risks",
      },
    },
  },
  agentTask: {
    folders: [
      {
        name: "app/",
        files: [
          { name: "api.py", added: 8 },
          { name: "search.py", added: 32 },
        ],
      },
      { name: "tests/", files: [{ name: "test_search.py", added: 24 }] },
    ],
    read: "app/api.py",
    edited: "app/search.py",
    test: "uv run pytest",
    running: { name: "tests/test_search.py", outcome: "···" },
  },
};

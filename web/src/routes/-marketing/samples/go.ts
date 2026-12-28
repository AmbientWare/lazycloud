import type { LanguageSamples } from "./sample";

export const goSamples: LanguageSamples = {
  shop: {
    file: "app.go",
    code: `var app = lazycloud.NewApp("shop")

type Order struct {
	Item     string \`json:"item"\`
	Quantity int    \`json:"quantity"\`
}

var createOrder = app.Endpoint("create_order",
	func(ctx context.Context, order Order) (Order, error) {
		return order, nil
	}, lazycloud.EndpointOptions{Route: "/orders"})

type Receipt struct {
	OrderID string \`json:"order_id"\`
}

var sendReceipt = app.Function("send_receipt",
	func(ctx context.Context, receipt Receipt) (lazycloud.None, error) {
		return lazycloud.None{}, emailReceipt(ctx, receipt.OrderID)
	}, lazycloud.FunctionOptions{Retries: new(3)})

var weeklyReport = app.Function("weekly_report",
	func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
		return lazycloud.None{}, send(ctx, totals(lastWeek()))
	}, lazycloud.FunctionOptions{Cron: "0 9 * * 1"})`,
  },
  workloads: {
    apis: {
      file: "api.go",
      code: `var countWords = app.Endpoint("count_words",
	func(ctx context.Context, in Text) (Count, error) {
		words := strings.Fields(in.Text)
		return Count{Words: len(words)}, nil
	}, lazycloud.EndpointOptions{Route: "/count"})`,
      focusLine: 4,
      variables: [
        ["in.Text", '"hello cloud"'],
        ["words", '["hello", "cloud"]'],
      ],
      resultType: "Count",
      result: "{Words:2}",
      deployed: '{"words": 2}',
    },
    functions: {
      file: "sales.go",
      code: `var totalSales = app.Function("total_sales",
	func(ctx context.Context, in Batch) (sum int, err error) {
		for _, amount := range in.Amounts {
			sum += amount
		}
		return sum, nil
	}, lazycloud.FunctionOptions{CPU: 1})`,
      focusLine: 6,
      resultType: "int",
      result: "440",
      deployed: "440",
    },
    sandboxes: {
      file: "agent.go",
      code: `var workspace = app.Sandbox("workspace",
	lazycloud.SandboxOptions{
		CPU:    2,
		Memory: "2Gi",
	})`,
      focusLine: 3,
      files: ["app.go", "app_test.go"],
      tests: {
        command: "go test ./...",
        runs: [
          ["example.com/shop/api", "ok"],
          ["example.com/shop/auth", "ok"],
        ],
      },
      project: ["api/", "auth/", "go.mod"],
      process: "go",
      resultType: "go test",
      result: "ok",
      deployed: "ok",
    },
    services: {
      file: "web.go",
      code: `var web = app.Web("web", routes(), lazycloud.WebOptions{})

func routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /orders", listOrders)
	mux.HandleFunc("GET /orders/{id}", getOrder)
	mux.HandleFunc("GET /status", status)
	return mux
}`,
      focusLine: 6,
      kind: "http.Handler",
      resultType: "GET /orders/7",
      result: "200 OK",
      deployed: "http.ServeMux",
    },
    pods: {
      file: "server.go",
      code: `var web = app.Pod("web", lazycloud.PodOptions{
	Image:      &lazycloud.Image{Base: "nginx:1.29"},
	Command:    []string{"nginx", "-g", "daemon off;"},
	Ports:      map[string]int{"http": 80},
	Authorized: new(true),
})`,
      focusLine: 4,
      resultType: "HTTP :80",
      result: "200 OK",
      deployed: "Running",
    },
    schedules: {
      file: "jobs.go",
      code: `var heartbeat = app.Function("heartbeat",
	func(context.Context, lazycloud.None) (string, error) {
		return "ok", nil
	}, lazycloud.FunctionOptions{Cron: "0 2 * * *"})`,
      focusLine: 3,
      resultType: "string",
      result: '"ok"',
      deployed: '"ok"',
    },
  },
  typedClient: {
    source: {
      file: "app.go",
      code: `var app = lazycloud.NewApp("review_app")

type Patch struct {
	Diff string \`json:"diff"\`
}

type Review struct {
	Summary string   \`json:"summary"\`
	Risks   []string \`json:"risks"\`
}

var reviewPatch = app.Endpoint("review_patch",
	func(ctx context.Context, patch Patch) (Review, error) {
		var added []string
		for line := range strings.Lines(patch.Diff) {
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
				added = append(added, line)
			}
		}
		review := Review{Summary: fmt.Sprint(len(added), " added lines")}
		if strings.Contains(strings.Join(added, ""), "TODO") {
			review.Risks = []string{"Review added TODOs"}
		}
		return review, nil
	}, lazycloud.EndpointOptions{Route: "/review"})

type Commit struct {
	SHA string \`json:"commit_sha"\`
}

var runChecks = app.Function("run_checks",
	func(ctx context.Context, commit Commit) (map[string]bool, error) {
		notHex := strings.Trim(commit.SHA, "0123456789abcdef")
		valid := len(commit.SHA) == 40 && notHex == ""
		return map[string]bool{"valid_commit_sha": valid}, nil
	}, lazycloud.FunctionOptions{Retries: new(3)})

func main() { lazycloud.Main(nil, app) }`,
    },
    path: "lazycloudclients/reviewapp",
    version: "version 84bd1a7c20f3",
    files: ["reviewapp.go", "lazycloud-clients.lock.json"],
    symbols: [
      { name: "ReviewPatchInput", kind: "model", signature: "struct{ Diff string }" },
      { name: "Review", kind: "model", signature: "struct{ Summary string; Risks []string }" },
      {
        name: "ReviewPatch.Request",
        kind: "endpoint",
        signature: "(ctx, ReviewPatchInput) (Review, error)",
      },
      {
        name: "RunChecks.Remote",
        kind: "function",
        signature: "(ctx, RunChecksInput) (map[string]bool, error)",
      },
    ],
    caller: {
      file: "release.go",
      manifest: "go.mod",
      toolchain: "go 1.27",
      lines: {
        before: [
          'import "example.com/shop/lazycloudclients/reviewapp"',
          "in := reviewapp.ReviewPatchInput{Diff: patch}",
        ],
        call: { typed: "review, err := reviewapp.ReviewPatch.", accepted: "Request(ctx, in)" },
        between: ["if err != nil {", "\treturn err", "}"],
        readsField: "risks := review.Risks",
        after: [
          "commit := reviewapp.RunChecksInput{CommitSha: sha}",
          "checks, err := reviewapp.RunChecks.Remote(ctx, commit)",
        ],
      },
      completion: {
        owner: "reviewapp.ReviewPatch",
        members: [
          { badge: "func", name: "Request", signature: "(ctx, ReviewPatchInput) (Review, error)" },
          { badge: "field", name: "Timeout", signature: "time.Duration" },
        ],
      },
      returned: {
        declaration: "review Review",
        fields: [
          { name: "Summary", signature: "Summary string" },
          { name: "Risks", signature: "Risks []string" },
        ],
        read: "Risks",
      },
    },
  },
  agentTask: {
    folders: [
      { name: "api/", files: [{ name: "api.go", added: 8 }] },
      {
        name: "search/",
        files: [
          { name: "search.go", added: 32 },
          { name: "search_test.go", added: 24 },
        ],
      },
    ],
    read: "api/api.go",
    edited: "search/search.go",
    test: "go test ./...",
    running: { name: "example.com/shop/search", outcome: "ok" },
  },
};

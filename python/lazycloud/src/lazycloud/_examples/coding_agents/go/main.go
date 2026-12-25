// Coding-agents is a devbox to work with coding agents, GitHub issues turned
// into pull requests in sandboxes, and a nightly eval of the agent.
//
// Store the secrets with `go run . configure`, deploy with
// `lazycloud deploy .`, then build the repository snapshot with
// `go run . snapshot`.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
	"golang.org/x/term"

	"coding-agents/internal/agent"
	"coding-agents/internal/evals"
	"coding-agents/internal/github"
	"coding-agents/internal/settings"
	"coding-agents/internal/webhook"
)

var app = lazycloud.NewApp("coding_agents")

var (
	anthropicAPIKey     = lazycloud.Secret{Name: "ANTHROPIC_API_KEY"}
	githubToken         = lazycloud.Secret{Name: "GITHUB_TOKEN"}
	githubWebhookSecret = lazycloud.Secret{Name: "GITHUB_WEBHOOK_SECRET"}
)

const goImage = "golang:1.27.4-trixie"

// agentImage is where agents work as the unprivileged agent user, with Claude
// Code on a checksum-verified Node.js and Go for Go repositories.
var agentImage = &lazycloud.Image{Base: goImage, Commands: []string{
	"apt-get update && apt-get install -y --no-install-recommends xz-utils && rm -rf /var/lib/apt/lists/*",
	"curl -fsSL -o /tmp/node.tar.xz https://nodejs.org/dist/v22.23.3/node-v22.23.3-linux-x64.tar.xz " +
		"&& echo 'df450af89261115ef9f9e3830c3eeb2cc9213b63c720b1af623cb5dcbe2e02de  /tmp/node.tar.xz' | sha256sum --check " +
		"&& tar -xJf /tmp/node.tar.xz -C /usr/local --strip-components=1 && rm /tmp/node.tar.xz",
	"npm install --global --no-audit --no-fund @anthropic-ai/claude-code@2.1.282 && npm cache clean --force",
	"useradd --create-home --shell /bin/bash agent",
}}

// You work with an agent in the devbox over SSH. The root disk keeps clones,
// logins and shell history between sessions; an hour of idle time lets an agent
// left running in tmux finish after you disconnect.
var _ = app.Devbox("agent-box", lazycloud.DevboxOptions{
	Image: &lazycloud.Image{Base: goImage, Commands: []string{
		"apt-get update && apt-get install -y --no-install-recommends gh jq ripgrep tmux && rm -rf /var/lib/apt/lists/*",
	}},
	Agents:   []lazycloud.AgentHarness{lazycloud.ClaudeCode, lazycloud.Codex},
	RootDisk: "50Gi",
	CPU:      2,
	Memory:   "8Gi",
	KeepWarm: new(time.Hour),
	Secrets:  []string{anthropicAPIKey.Name, githubToken.Name},
})

// repoBuilder clones the repository and installs its dependencies, so it is the
// only agent sandbox with open network. Its filesystem becomes the repository
// snapshot.
var repoBuilder = app.Sandbox("repo-builder", lazycloud.SandboxOptions{
	Image:        agentImage,
	CPU:          2,
	Memory:       "4Gi",
	KeepWarm:     new(30 * time.Minute),
	ReadyTimeout: 10 * time.Minute,
})

// evalSandbox starts each eval task from the clean agent image. It reaches only
// the model API.
var evalSandbox = app.Sandbox("eval", lazycloud.SandboxOptions{
	Image:        agentImage,
	CPU:          0.5,
	Memory:       "1Gi",
	AllowList:    []string{agent.ModelAPIRange},
	KeepWarm:     new(5 * time.Minute),
	Preemptible:  new(false),
	ReadyTimeout: 10 * time.Minute,
})

// issueSandbox is a sandbox on the repository snapshot that reaches only the
// model API.
//
// The image is the newest snapshot, known only at run time, so each run declares
// the sandbox on its own App value under this app's name.
func issueSandbox(imageID string) *lazycloud.Sandbox {
	return lazycloud.NewApp(app.Name()).Sandbox("issue", lazycloud.SandboxOptions{
		Image:        &lazycloud.Image{ID: imageID},
		CPU:          1,
		Memory:       "4Gi",
		AllowList:    []string{agent.ModelAPIRange},
		KeepWarm:     new(5 * time.Minute),
		Preemptible:  new(false),
		ReadyTimeout: 10 * time.Minute,
	})
}

var solveIssue = app.Function("solve-issue", solve, lazycloud.FunctionOptions{
	// Issue runs push branches with git.
	Image: &lazycloud.Image{Commands: []string{
		"apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/*",
	}},
	CPU:             0.25,
	Memory:          "512Mi",
	Timeout:         settings.AgentTimeout + 30*time.Minute,
	Retries:         new(0),
	Preemptible:     new(false),
	MaxPendingTasks: settings.MaxWaitingIssues,
	Autoscaler:      &lazycloud.Autoscaler{MaxContainers: settings.MaxParallelIssues},
	Secrets:         []string{anthropicAPIKey.Name, githubToken.Name},
})

// GitHub cannot send a LazyCloud token, so the route is public and every
// delivery must carry the webhook secret's signature.
var _ = app.Web("webhook", webhook.New(os.Getenv(githubWebhookSecret.Name), startIssue), lazycloud.WebOptions{
	CPU:        0.25,
	Memory:     "256Mi",
	Timeout:    30 * time.Second,
	KeepWarm:   new(5 * time.Minute),
	Authorized: new(false),
	Secrets:    []string{githubWebhookSecret.Name},
})

type evalInput struct {
	Name string `json:"name"`
}

var evalTask = app.Function("eval-task", func(ctx context.Context, in evalInput) (evals.Result, error) {
	instance, stop, err := agent.Start(ctx, evalSandbox)
	if err != nil {
		return evals.Result{}, err
	}
	defer stop()
	return evals.Run(ctx, instance, in.Name, os.Getenv(anthropicAPIKey.Name))
}, lazycloud.FunctionOptions{
	CPU:         0.25,
	Memory:      "256Mi",
	Timeout:     settings.AgentTimeout + 15*time.Minute,
	Retries:     new(0),
	Preemptible: new(false),
	Autoscaler:  &lazycloud.Autoscaler{MaxContainers: len(evals.Tasks())},
	Secrets:     []string{anthropicAPIKey.Name},
})

var _ = app.Function("nightly-eval", nightlyEval, lazycloud.FunctionOptions{
	Cron:        "0 6 * * *",
	CPU:         0.125,
	Memory:      "256Mi",
	Timeout:     settings.AgentTimeout + 30*time.Minute,
	Retries:     new(0),
	Preemptible: new(false),
	Secrets:     []string{githubToken.Name},
})

func nightlyEval(ctx context.Context, _ lazycloud.None) (evals.Report, error) {
	report := evals.Report{Day: time.Now().UTC().Format(time.DateOnly)}
	var inputs []evalInput
	for _, task := range evals.Tasks() {
		inputs = append(inputs, evalInput{Name: task})
	}
	calls, err := evalTask.SpawnMap(ctx, inputs)
	if err != nil {
		return report, err
	}
	for i, call := range calls {
		done, err := call.Wait(ctx)
		if err != nil {
			return report, err
		}
		result := done.Value
		if err := done.Err(); err != nil {
			result = evals.Result{Task: inputs[i].Name, Error: new(err.Error())}
		}
		report.Results = append(report.Results, result)
	}
	scores, err := report.Markdown()
	if err != nil {
		return report, err
	}
	fmt.Print(scores)
	if settings.EvalIssue != 0 {
		repository := github.Repository{Name: settings.Repository, Token: os.Getenv(githubToken.Name)}
		return report, repository.Comment(ctx, settings.EvalIssue, scores)
	}
	return report, nil
}

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	switch strings.Join(os.Args[1:], " ") {
	case "configure":
		return configure(ctx)
	case "snapshot":
		return buildSnapshot(ctx)
	case "delete-state":
		return snapshots.Delete(ctx) // The claims are in the same map.
	}
	return errors.New("usage: go run . configure | snapshot | delete-state")
}

// configure stores the three credentials the system reads as workspace secrets.
// An empty answer keeps the value already stored.
func configure(ctx context.Context) error {
	for _, ask := range []struct {
		secret lazycloud.Secret
		prompt string
	}{
		{anthropicAPIKey, "Anthropic API key: "},
		{githubToken, "GitHub token with read and write access to contents, issues and pull requests: "},
		{githubWebhookSecret, "GitHub webhook secret: "},
	} {
		fmt.Print(ask.prompt)
		typed, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return fmt.Errorf("read %s: %w", ask.secret.Name, err)
		}
		if value := strings.TrimSpace(string(typed)); value != "" {
			if err := ask.secret.Set(ctx, value); err != nil {
				return err
			}
		}
	}
	return nil
}

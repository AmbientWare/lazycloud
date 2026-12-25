// Package issues works one GitHub issue: agent in a sandbox, tests, then a pull
// request.
package issues

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"strings"
	"text/template"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"coding-agents/internal/agent"
	"coding-agents/internal/github"
	"coding-agents/internal/settings"
)

//go:embed *.tmpl
var files embed.FS

var templates = template.Must(template.ParseFS(files, "*.tmpl"))

const patchPath = "/tmp/agent.patch"

// Job is an issue to work on.
type Job struct {
	Repository string `json:"repository"`
	Number     int    `json:"number"`
	Title      string `json:"title"`
	Body       string `json:"body"`
}

// Outcome is what became of an issue. PullRequest is nil when the agent changed
// nothing.
type Outcome struct {
	Issue        int     `json:"issue"`
	PullRequest  *string `json:"pull_request"`
	TestsPassed  bool    `json:"tests_passed"`
	AgentCostUSD float64 `json:"agent_cost_usd"`
}

type suite struct {
	Passed bool
	Output string
}

// Solve runs the agent on a job in a sandbox started from the snapshot, and
// opens a pull request with its change.
func Solve(ctx context.Context, instance *lazycloud.SandboxInstance, job Job, snapshot Snapshot, repository github.Repository, apiKey string) (Outcome, error) {
	outcome := Outcome{Issue: job.Number}
	if err := agent.PinModelAPI(ctx, instance); err != nil {
		return outcome, err
	}
	prompt, err := render("prompt.tmpl", struct {
		Job
		TestCommand string
	}{job, settings.TestCommand})
	if err != nil {
		return outcome, err
	}
	session, err := agent.Work(ctx, instance, agent.RepositoryDir, prompt, apiKey)
	if err != nil {
		return outcome, err
	}
	tests, err := runTests(ctx, instance)
	if err != nil {
		return outcome, err
	}
	outcome.TestsPassed, outcome.AgentCostUSD = tests.Passed, session.TotalCostUSD

	patch, err := changes(ctx, instance, snapshot.Commit)
	if err != nil {
		return outcome, err
	}
	if len(patch) == 0 {
		return outcome, repository.Comment(ctx, job.Number,
			"The agent finished without changing any files.\n\n"+session.Result)
	}
	branch := fmt.Sprintf("agent/issue-%d", job.Number)
	message := fmt.Sprintf("%s\n\nCloses #%d", job.Title, job.Number)
	if err := repository.PushPatch(ctx, snapshot.Commit, branch, message, patch); err != nil {
		return outcome, err
	}
	body, err := render("pull_request.tmpl", struct {
		Job         Job
		Session     agent.Session
		Tests       suite
		TestCommand string
	}{job, session, tests, settings.TestCommand})
	if err != nil {
		return outcome, err
	}
	address, err := repository.OpenPullRequest(ctx, branch, snapshot.Branch, job.Title, body)
	if err != nil {
		return outcome, err
	}
	outcome.PullRequest = &address
	return outcome, nil
}

// runTests is the test command's verdict; a run past its time limit counts as
// failed.
func runTests(ctx context.Context, instance *lazycloud.SandboxInstance) (suite, error) {
	limited, cancel := context.WithTimeout(ctx, settings.TestTimeout)
	defer cancel()
	done, err := instance.Run(limited, agent.Command(agent.RepositoryDir, "sh", "-c", settings.TestCommand))
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return suite{Output: fmt.Sprintf("Stopped after %s.", settings.TestTimeout)}, nil
	}
	if err != nil {
		return suite{}, err
	}
	return suite{Passed: *done.ExitCode == 0, Output: agent.Tail(done.Stdout+done.Stderr, 3000)}, nil
}

// changes is every change since the base commit, committed or not, as a
// binary-safe patch.
//
// git add honours .gitignore, so build output and caches stay out of the patch.
func changes(ctx context.Context, instance *lazycloud.SandboxInstance, baseCommit string) ([]byte, error) {
	_, err := agent.Run(ctx, instance, 2*time.Minute, agent.Command(agent.RepositoryDir,
		"sh", "-c", `git add --all && git diff --cached --binary "$1" > "$2"`, "sh", baseCommit, patchPath))
	if err != nil {
		return nil, err
	}
	written, err := instance.Files.Stat(ctx, patchPath)
	if err != nil {
		return nil, err
	}
	if written.Size > settings.MaxPatchBytes {
		return nil, fmt.Errorf("the change is %d bytes; the limit is %d", written.Size, settings.MaxPatchBytes)
	}
	return instance.Files.Read(ctx, patchPath)
}

func render(name string, view any) (string, error) {
	var text strings.Builder
	err := templates.ExecuteTemplate(&text, name, view)
	return text.String(), err
}

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"coding-agents/internal/agent"
	"coding-agents/internal/github"
	"coding-agents/internal/issues"
	"coding-agents/internal/settings"
)

const (
	stateMap    = "coding-agents"
	snapshotKey = "repo-snapshot"
	claimTTL    = 2 * time.Hour
)

// One map holds the repository snapshot and a claim per issue an agent is
// working on.
var (
	snapshots = lazycloud.Map[issues.Snapshot]{Name: stateMap}
	claims    = lazycloud.Map[int]{Name: stateMap}
)

func claimKey(job issues.Job) string { return fmt.Sprintf("issue-%d", job.Number) }

// startIssue claims the issue and starts a worker on it. An issue already
// claimed keeps its run, and has no new task.
//
// The webhook runs one request at a time in one container, so the check and the
// claim cannot race.
func startIssue(ctx context.Context, job issues.Job) (task string, err error) {
	claimed, err := claims.Has(ctx, claimKey(job))
	if err != nil || claimed {
		return "", err
	}
	if err := claims.SetTTL(ctx, claimKey(job), job.Number, claimTTL); err != nil {
		return "", err
	}
	call, err := solveIssue.Spawn(ctx, job)
	if err != nil {
		return "", errors.Join(err, release(ctx, job))
	}
	return call.ID(), nil
}

// solve is the solve-issue function. It tells the issue when a run fails.
func solve(ctx context.Context, job issues.Job) (issues.Outcome, error) {
	repository := github.Repository{Name: job.Repository, Token: os.Getenv(githubToken.Name)}
	outcome, err := solveInSandbox(ctx, job, repository)
	ctx = context.WithoutCancel(ctx)
	if err != nil {
		reason := agent.Head(err.Error(), 1000)
		err = errors.Join(err, repository.Comment(ctx, job.Number, "The agent run failed:\n\n```\n"+reason+"\n```"))
	}
	return outcome, errors.Join(err, release(ctx, job))
}

// release lets the next label start a run. A run started by hand has no claim.
func release(ctx context.Context, job issues.Job) error {
	err := claims.DeleteKey(ctx, claimKey(job))
	if refused, ok := errors.AsType[*lazycloud.APIError](err); ok && refused.Code == lazycloud.CodeNotFound {
		return nil
	}
	return err
}

func solveInSandbox(ctx context.Context, job issues.Job, repository github.Repository) (issues.Outcome, error) {
	snapshot, ok, err := snapshots.Get(ctx, snapshotKey)
	if err != nil {
		return issues.Outcome{}, err
	}
	if !ok {
		return issues.Outcome{}, errors.New("run `go run . snapshot` first")
	}
	instance, stop, err := agent.Start(ctx, issueSandbox(snapshot.ImageID))
	if err != nil {
		return issues.Outcome{}, err
	}
	defer stop()
	return issues.Solve(ctx, instance, job, snapshot, repository, os.Getenv(anthropicAPIKey.Name))
}

// buildSnapshot saves the repository snapshot that issue sandboxes start from.
// Run it after deploying, and again when the default branch or its dependencies
// have moved far enough that agents should see the change.
func buildSnapshot(ctx context.Context) error {
	token, err := githubToken.Get(ctx)
	if err != nil {
		return err
	}
	instance, stop, err := agent.Start(ctx, repoBuilder)
	if err != nil {
		return err
	}
	defer stop()
	snapshot, err := issues.BuildSnapshot(ctx, instance, github.Repository{Name: settings.Repository, Token: token})
	if err != nil {
		return err
	}
	if err := snapshots.SetTTL(ctx, snapshotKey, snapshot, 0); err != nil {
		return err
	}
	fmt.Printf("Snapshot %s: %s %s at %.12s\n", snapshot.ImageID, settings.Repository, snapshot.Branch, snapshot.Commit)
	return nil
}

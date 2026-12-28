// Package settings says what to point the system at and how far an agent may
// go. Edit it before deploying.
package settings

import "time"

const (
	// Repository is the GitHub repository the agents work on, as owner/name.
	Repository = "your-org/your-repo"
	// TriggerLabel on an issue hands the issue to an agent.
	TriggerLabel = "agent"
	// EvalIssue gets the nightly eval scores as a comment; 0 only logs them.
	EvalIssue = 0
)

// Both commands run inside the repository as the agent user. Setup runs once,
// when the snapshot is built with network access; tests run offline inside the
// sandbox.
const (
	SetupCommand = "go mod download"
	TestCommand  = "go test ./..."
)

// Claude Code settings for every agent run.
const (
	AgentModel        = "sonnet"
	AgentMaxTurns     = 60
	AgentMaxBudgetUSD = 5.0
	AgentTimeout      = 30 * time.Minute
	TestTimeout       = 10 * time.Minute
)

const (
	// MaxParallelIssues is how many issue runs work at once, and
	// MaxWaitingIssues how many wait for a slot before new ones are refused.
	MaxParallelIssues = 3
	MaxWaitingIssues  = 20
	// MaxIssueChars is the longest issue body handed to the agent; GitHub
	// allows 65,536 characters.
	MaxIssueChars = 20_000
	// MaxPatchBytes is the largest change an agent may propose in one pull
	// request.
	MaxPatchBytes = 1_000_000

	CommitAuthor = "coding-agents"
	CommitEmail  = "coding-agents@users.noreply.github.com"
)

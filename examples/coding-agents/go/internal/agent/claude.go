package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"coding-agents/internal/settings"
)

// Session holds the fields of Claude Code's JSON result this system reads.
type Session struct {
	Subtype      string  `json:"subtype"`
	IsError      bool    `json:"is_error"`
	Result       string  `json:"result"`
	Turns        int     `json:"num_turns"`
	TotalCostUSD float64 `json:"total_cost_usd"`
}

// Work runs one headless Claude Code session in a directory and returns its
// result.
//
// --bare skips hooks, plugins and MCP servers found on disk, so a run depends
// only on these flags. The turn, budget and time limits each end a run early.
func Work(ctx context.Context, instance *lazycloud.SandboxInstance, dir, prompt, apiKey string) (Session, error) {
	command := Command(dir, "claude",
		"--bare",
		"--print",
		"--output-format", "json",
		"--model", settings.AgentModel,
		"--max-turns", strconv.Itoa(settings.AgentMaxTurns),
		"--max-budget-usd", strconv.FormatFloat(settings.AgentMaxBudgetUSD, 'f', 2, 64),
		"--permission-mode", "bypassPermissions",
		"--no-session-persistence",
		prompt,
	)
	command.Env["ANTHROPIC_API_KEY"] = apiKey
	command.Env["CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"] = "1"
	ctx, cancel := context.WithTimeout(ctx, settings.AgentTimeout)
	defer cancel()
	done, err := instance.Run(ctx, command)
	if err != nil {
		return Session{}, fmt.Errorf("run claude: %w", err)
	}
	return parseSession(done)
}

// parseSession reads the one JSON result Claude Code prints, also when it stops
// at a limit.
//
// A limit stops a run with its own subtype. An API failure, such as a rejected
// key, reports subtype "success" with is_error set, and is an error here.
func parseSession(done lazycloud.ProcessInfo) (Session, error) {
	var session Session
	if err := json.Unmarshal([]byte(done.Stdout), &session); err != nil {
		return session, fmt.Errorf("claude exited with %d without a JSON result: %s", *done.ExitCode, Tail(done.Stdout+done.Stderr, 2000))
	}
	if session.IsError && session.Subtype == "success" {
		return session, errors.New("claude failed: " + Tail(session.Result, 2000))
	}
	return session, nil
}

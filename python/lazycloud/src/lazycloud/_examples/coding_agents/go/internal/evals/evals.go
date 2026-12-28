// Package evals scores the agent on small tasks whose hidden checks it never
// sees.
package evals

import (
	"context"
	"embed"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"text/template"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"coding-agents/internal/agent"
)

//go:embed testdata
var testdata embed.FS

//go:embed *.tmpl
var files embed.FS

var templates = template.Must(template.New("").Funcs(template.FuncMap{
	"fixed": func(digits int, number float64) string { return strconv.FormatFloat(number, 'f', digits, 64) },
}).ParseFS(files, "*.tmpl"))

const (
	taskDir      = agent.Home + "/task"
	hiddenChecks = "hidden_test.go"
	goMod        = "module task\n\ngo 1.27.0\n"
)

// Result is how the agent did on one task. The measurements are nil when the
// run failed with Error.
type Result struct {
	Task         string   `json:"task"`
	Passed       bool     `json:"passed"`
	AgentCostUSD *float64 `json:"agent_cost_usd"`
	AgentTurns   *int     `json:"agent_turns"`
	Seconds      *float64 `json:"seconds"`
	Error        *string  `json:"error"`
}

// Report is one night's results.
type Report struct {
	Day     string   `json:"day" schema:"format=date"`
	Results []Result `json:"results"`
}

// PassPercent is how many of 100 tasks would pass.
func (r Report) PassPercent() float64 {
	passed := 0
	for _, result := range r.Results {
		if result.Passed {
			passed++
		}
	}
	return float64(passed) * 100 / float64(len(r.Results))
}

// AgentCostUSD is the model spend of every task together.
func (r Report) AgentCostUSD() float64 {
	total := 0.0
	for _, result := range r.Results {
		if result.AgentCostUSD != nil {
			total += *result.AgentCostUSD
		}
	}
	return total
}

// Markdown is the report as a table for a GitHub comment.
func (r Report) Markdown() (string, error) {
	var text strings.Builder
	err := templates.ExecuteTemplate(&text, "report.tmpl", r)
	return text.String(), err
}

// Tasks are the names of the tasks in testdata.
func Tasks() []string {
	directories, _ := fs.ReadDir(testdata, "testdata") // The directory is part of the program.
	names := make([]string, len(directories))
	for i, directory := range directories {
		names[i] = directory.Name()
	}
	return names
}

// Run gives the agent one task, then scores its work with checks it could not
// read.
func Run(ctx context.Context, instance *lazycloud.SandboxInstance, name, apiKey string) (Result, error) {
	began := time.Now()
	task, err := fs.Sub(testdata, path.Join("testdata", name))
	if err != nil {
		return Result{}, err
	}
	if err := agent.PinModelAPI(ctx, instance); err != nil {
		return Result{}, err
	}
	if err := uploadWorkspace(ctx, instance, task); err != nil {
		return Result{}, err
	}
	instructions, err := fs.ReadFile(task, "task.md")
	if err != nil {
		return Result{}, err
	}
	var prompt strings.Builder
	view := struct{ Instructions string }{string(instructions)}
	if err := templates.ExecuteTemplate(&prompt, "prompt.tmpl", view); err != nil {
		return Result{}, err
	}
	session, err := agent.Work(ctx, instance, taskDir, prompt.String(), apiKey)
	if err != nil {
		return Result{}, err
	}
	passed, err := passesHiddenChecks(ctx, instance, task)
	if err != nil {
		return Result{}, err
	}
	return Result{
		Task:         name,
		Passed:       passed,
		AgentCostUSD: &session.TotalCostUSD,
		AgentTurns:   &session.Turns,
		Seconds:      new(time.Since(began).Seconds()),
	}, nil
}

func uploadWorkspace(ctx context.Context, instance *lazycloud.SandboxInstance, task fs.FS) error {
	if err := instance.Files.Write(ctx, taskDir+"/go.mod", []byte(goMod), 0); err != nil {
		return err
	}
	sources, err := fs.Glob(task, "workspace/*")
	if err != nil {
		return err
	}
	for _, source := range sources {
		content, err := fs.ReadFile(task, source)
		if err != nil {
			return err
		}
		if err := instance.Files.Write(ctx, path.Join(taskDir, path.Base(source)), content, 0); err != nil {
			return err
		}
	}
	_, err = agent.Run(ctx, instance, 30*time.Second, lazycloud.SandboxCommand{
		Command: []string{"chown", "-R", "agent:agent", taskDir},
		CWD:     "/",
	})
	return err
}

// passesHiddenChecks uploads the checks after the agent stopped, in place of
// every test the agent wrote: one of those could keep the checks from compiling
// or change how they run.
func passesHiddenChecks(ctx context.Context, instance *lazycloud.SandboxInstance, task fs.FS) (bool, error) {
	_, err := agent.Run(ctx, instance, 30*time.Second, agent.Command(taskDir, "sh", "-c", "rm -f ./*_test.go"))
	if err != nil {
		return false, err
	}
	checks, err := fs.ReadFile(task, hiddenChecks)
	if err != nil {
		return false, err
	}
	if err := instance.Files.Write(ctx, path.Join(taskDir, hiddenChecks), checks, 0); err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	done, err := instance.Run(ctx, agent.Command(taskDir, "go", "test", "."))
	if err != nil {
		return false, err
	}
	return *done.ExitCode == 0, nil
}

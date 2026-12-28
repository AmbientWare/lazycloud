package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DeployOptions configures the deploy of an app.
type DeployOptions struct {
	// SourceRoot is the directory sent along with the program; the working
	// directory when empty.
	SourceRoot string
	// Prune removes the deployed workloads the app no longer defines.
	Prune bool
}

// WorkloadDeployOptions configures the deploy of one workload.
type WorkloadDeployOptions struct {
	// SourceRoot is the directory sent along with the program; the working
	// directory when empty.
	SourceRoot string
}

// ServeOptions configures a preview.
type ServeOptions struct {
	// Timeout stops the preview after so long, in whole seconds rounded up; it
	// runs until stopped when zero.
	Timeout time.Duration
	// SyncDir is the directory the preview follows; the working directory when
	// empty.
	SyncDir string
}

// ShellOptions configures a shell.
type ShellOptions struct {
	// SyncDir is a directory copied into the container and kept up to date
	// while the shell is open.
	SyncDir string
}

// Deployable is a workload that can be deployed on its own.
type Deployable struct {
	app  *App
	kind WorkloadKind
	name string
}

func (d *Deployable) identity() (WorkloadKind, string) { return d.kind, d.name }

func selector(kind WorkloadKind, name string) string { return string(kind) + "." + name }

// Previewable is a Deployable that Serve can preview.
type Previewable struct{ Deployable }

const everyWorkload = "*"

// Deploy builds the program with the lazycloud CLI and makes every workload of
// the app current, except its sandboxes.
func (a *App) Deploy(ctx context.Context, options DeployOptions) (Deployment, error) {
	return a.deploy(ctx, everyWorkload, options)
}

// Plan is what Deploy with the same options would do, without doing it. An
// item's Refusals say why Deploy would fail.
func (a *App) Plan(ctx context.Context, options DeployOptions) (DeploymentPlan, error) {
	arguments, err := a.deployment(everyWorkload, options)
	if err != nil {
		return DeploymentPlan{}, err
	}
	plan, err := askDeploy[DeploymentPlan](ctx, append(arguments, "--plan")...)
	if _, refused := errors.AsType[*DeploymentRefusedError](err); refused && plan.App != "" {
		err = nil
	}
	return plan, err
}

// Serve is Previewable.Serve for an app with one workload that can be
// previewed.
func (a *App) Serve(ctx context.Context, options ServeOptions) error {
	var served []string
	for _, w := range a.workloads {
		if kind, name := w.identity(); kind == KindFunction || kind == KindEndpoint || kind == KindWeb {
			served = append(served, name)
		}
	}
	if len(served) != 1 {
		return &ConfigurationError{Message: fmt.Sprintf("app %s has %d workloads to preview, not one: %s; call Serve on one of its functions, endpoints or web apps",
			a.name, len(served), cmp.Or(strings.Join(served, ", "), "none"))}
	}
	return a.serve(ctx, everyWorkload, options)
}

// Deploy builds the program with the lazycloud CLI and makes this workload
// current. The app's other workloads stay as they are.
func (d *Deployable) Deploy(ctx context.Context, options WorkloadDeployOptions) (Deployment, error) {
	return d.app.deploy(ctx, selector(d.identity()), DeployOptions{SourceRoot: options.SourceRoot})
}

// Shell opens a shell on this process's terminal, in a new container of the
// workload that runs the working tree. A shell that ends with a status other
// than zero is a CLIError that wraps an *exec.ExitError.
func (d *Deployable) Shell(ctx context.Context, options ShellOptions) error {
	reference, err := d.app.reference(selector(d.identity()))
	if err != nil {
		return err
	}
	return shell(ctx, options, reference)
}

// Shell is Deployable.Shell in a container that runs already.
func (k Container) Shell(ctx context.Context, options ShellOptions) error {
	if k.conn.workspace != "" {
		ctx = WithWorkspace(ctx, k.conn.workspace)
	}
	return shell(ctx, options, "--container-id", k.ID)
}

// Serve runs a preview of the workload that follows the working tree, and
// prints its output. It returns once the preview stopped, which it does when
// ctx ends. Calls and requests from this machine go to the preview while it
// runs.
func (p *Previewable) Serve(ctx context.Context, options ServeOptions) error {
	return p.app.serve(ctx, selector(p.identity()), options)
}

func (a *App) deploy(ctx context.Context, selected string, options DeployOptions) (Deployment, error) {
	arguments, err := a.deployment(selected, options)
	if err != nil {
		return Deployment{}, err
	}
	return askDeploy[Deployment](ctx, arguments...)
}

func askDeploy[T any](ctx context.Context, arguments ...string) (T, error) {
	answer, err := askCLI[struct {
		Apps []T `json:"apps"`
	}](ctx, arguments...)
	if len(answer.Apps) == 1 {
		return answer.Apps[0], err
	}
	if err == nil {
		err = unreadAnswer(arguments, fmt.Errorf("it is about %d apps, not one", len(answer.Apps)))
	}
	var none T
	return none, err
}

func (a *App) deployment(selected string, options DeployOptions) ([]string, error) {
	reference, err := a.reference(selected)
	arguments := []string{"deploy", reference}
	if options.SourceRoot != "" {
		arguments = append(arguments, "--source-root", options.SourceRoot)
	}
	if options.Prune {
		arguments = append(arguments, "--prune")
	}
	return arguments, err
}

func (a *App) serve(ctx context.Context, selected string, options ServeOptions) error {
	reference, err := a.reference(selected)
	if err != nil {
		return err
	}
	arguments := []string{"serve", reference}
	if options.Timeout != 0 {
		seconds, err := wholeSeconds("ServeOptions.Timeout", options.Timeout)
		if err != nil {
			return err
		}
		arguments = append(arguments, "--timeout", strconv.Itoa(seconds))
	}
	if options.SyncDir != "" {
		arguments = append(arguments, "--sync-dir", options.SyncDir)
	}
	return attachCLI(ctx, arguments...)
}

func shell(ctx context.Context, options ShellOptions, target ...string) error {
	arguments := append([]string{"shell"}, target...)
	if options.SyncDir != "" {
		arguments = append(arguments, "--sync-dir", options.SyncDir)
	}
	return attachCLI(ctx, arguments...)
}

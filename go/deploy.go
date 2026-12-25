package lazycloud

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// What a deploy did or would do.
type (
	Deployment         = api.Deployment
	DeploymentPlan     = api.DeploymentPlan
	DeploymentPlanItem = api.DeploymentPlanItem
	// Release is one version of a workload.
	Release = api.Release
	// PlanAction is what a deploy would do to one workload.
	PlanAction = api.DeploymentPlanAction
)

const (
	// PlanAdd deploys a new workload and PlanRedeploy one that exists.
	PlanAdd      PlanAction = api.Add
	PlanRedeploy PlanAction = api.Redeploy
	// PlanRetain leaves a workload the app no longer defines deployed.
	// PlanRemove deletes it, which takes Prune.
	PlanRetain PlanAction = api.Retain
	PlanRemove PlanAction = api.Remove
)

// DeployOptions configures a deploy.
type DeployOptions struct {
	// SourceRoot is the directory sent along with the program; the working
	// directory when empty.
	SourceRoot string
	// Prune removes the deployed workloads the app no longer defines. Only an
	// App can: deploying one workload with it is refused.
	Prune bool
}

// ServeOptions configures a preview.
type ServeOptions struct {
	// Timeout stops the preview after so many seconds; it runs until stopped
	// when zero.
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
	kind api.WorkloadKind
	name string
}

func (d *Deployable) identity() (api.WorkloadKind, string) { return d.kind, d.name }

// selector names one workload of an app.
func selector(kind api.WorkloadKind, name string) string { return string(kind) + "." + name }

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
	plan, err := askCLI[DeploymentPlan](ctx, append(arguments, "--diff")...)
	if _, refused := errors.AsType[*DeploymentRefusedError](err); refused {
		err = nil
	}
	return plan, err
}

// Serve is Previewable.Serve for an app with one workload that can be
// previewed.
func (a *App) Serve(ctx context.Context, options ServeOptions) error {
	return a.serve(ctx, everyWorkload, options)
}

// Deploy builds the program with the lazycloud CLI and makes this workload
// current. The app's other workloads stay as they are.
func (d *Deployable) Deploy(ctx context.Context, options DeployOptions) (Deployment, error) {
	return d.app.deploy(ctx, selector(d.identity()), options)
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
	return askCLI[Deployment](ctx, arguments...)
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
		arguments = append(arguments, "--timeout", strconv.Itoa(int(options.Timeout/time.Second)))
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

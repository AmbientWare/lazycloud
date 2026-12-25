package lazycloud

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestDeployingAndServingRunTheCLIOnTheWorkloadsDefinition(t *testing.T) {
	app := NewApp("shop")
	app.Package = "./cmd/shop"
	add := app.Function("add", func(context.Context, addInput) (int, error) { return 0, nil })
	chat := app.Realtime("chat", func(context.Context, string) (string, error) { return "", nil })
	worker := app.Pod("worker", PodOptions{})
	deployment := func(answer Deployment, err error) error {
		if err == nil && answer.App.Name != "shop" {
			err = errors.New("the deployment was not read")
		}
		return err
	}
	for want, act := range map[string]func(context.Context) error{
		"deploy ./cmd/shop:shop.* --source-root .. --prune --json": func(ctx context.Context) error {
			return deployment(app.Deploy(ctx, DeployOptions{SourceRoot: "..", Prune: true}))
		},
		"deploy ./cmd/shop:shop.pod.worker --json": func(ctx context.Context) error {
			return deployment(worker.Deploy(ctx, DeployOptions{}))
		},
		"deploy ./cmd/shop:shop.* --prune --diff --json": func(ctx context.Context) error {
			plan, err := app.Plan(ctx, DeployOptions{Prune: true})
			if err == nil && plan.App != "shop" {
				err = errors.New("the plan was not read")
			}
			return err
		},
		"serve ./cmd/shop:shop.*": func(ctx context.Context) error { return app.Serve(ctx, ServeOptions{}) },
		"serve ./cmd/shop:shop.web.chat --timeout 60 --sync-dir ..": func(ctx context.Context) error {
			return chat.Serve(ctx, ServeOptions{Timeout: time.Minute, SyncDir: ".."})
		},
		"shell ./cmd/shop:shop.function.add --sync-dir .": func(ctx context.Context) error {
			return add.Shell(ctx, ShellOptions{SyncDir: "."})
		},
		"shell --container-id c1": func(ctx context.Context) error { return Container{ID: "c1"}.Shell(ctx, ShellOptions{}) },
	} {
		newPlatform(t, nil)
		runs := installCLI(t, `case "$*" in *--diff*) echo '{"app": "shop"}';; *--json) echo '{"app": {"name": "shop"}, "releases": []}';; esac`)
		if err := act(t.Context()); err != nil {
			t.Errorf("%s: %v", want, err)
		}
		if ran, err := os.ReadFile(runs); err != nil || string(ran) != want+"|main\n" {
			t.Errorf("ran %q, %v, want %q", ran, err, want)
		}
	}
}

func TestAPlanHoldsWhatADeployWouldBeRefusedFor(t *testing.T) {
	newPlatform(t, nil)
	refusal := `{"error": {"type": "deploy_refused", "message": "no", "refusals": [` + noSecret + `]}}`
	installCLI(t, `echo '`+refusal+`' >&2
case "$*" in *--diff*) echo '{"app": "math", "prune": false, "items": [{"action": "add", "kind": "function", "name": "add", "versions": 0, "refusals": [`+noSecret+`]}]}';; esac
exit 1`)
	app := localAdd().app
	plan, err := app.Plan(t.Context(), DeployOptions{})
	if err != nil || len(plan.Items) != 1 || plan.Items[0].Action != PlanAdd || len(*plan.Items[0].Refusals) != 1 {
		t.Errorf("planned %+v, %v", plan, err)
	}
	_, err = app.Deploy(t.Context(), DeployOptions{})
	refused, ok := errors.AsType[*DeploymentRefusedError](err)
	if !ok || refused.Error() != "function add: no secret KEY; create it" {
		t.Errorf("a refused deploy gave %v", err)
	}
}

func TestACommandThatFailsSaysWhyOnceAndKeepsItsProgress(t *testing.T) {
	for name, test := range map[string]struct {
		script string
		want   error
	}{
		"with its error as JSON": {
			script: `echo '{"error": {"type": "conflict", "message": "taken", "hint": "wait"}}' >&2; exit 1`,
			want:   &CLIError{Command: "deploy ./cmd/math:math.*", Type: "conflict", Message: "taken", Hint: "wait"},
		},
		"while an image builds": {
			script: `echo '{"error": {"type": "image_build_failed", "message": "exit status 2"}}' >&2; exit 1`,
			want:   &ImageBuildError{Reason: "exit status 2"},
		},
		"without an error it can read": {
			script: `printf 'Traceback' >&2; exit 1`,
			want:   &CLIError{Command: "deploy ./cmd/math:math.*", Message: "building\nTraceback"},
		},
		"with an answer it cannot read": {
			script: `echo '['`,
			want:   &CLIError{Command: "deploy ./cmd/math:math.*", Message: "its answer cannot be read; update the CLI"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			newPlatform(t, nil)
			installCLI(t, "echo building >&2; "+test.script)
			var output strings.Builder
			_, err := localAdd().app.Deploy(WithOutput(t.Context(), &output), DeployOptions{})
			if failed, ok := errors.AsType[*CLIError](err); ok {
				if failed.Err == nil {
					t.Error("the cause is missing")
				}
				failed.Err = nil
			}
			if !reflect.DeepEqual(err, test.want) || output.String() != "building\n" {
				t.Errorf("got %#v, printed %q", err, output.String())
			}
		})
	}
}

func TestServeEndsWithItsContextAndAShellWithItsStatus(t *testing.T) {
	newPlatform(t, nil)
	started, startedIn, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	installCLI(t, `trap 'exit 0' INT; echo ready >&2; while :; do :; done`)
	go func() {
		defer cancel()
		_, _ = started.Read(make([]byte, 1))
	}()
	if err := localAdd().Serve(WithOutput(ctx, startedIn), ServeOptions{}); err != nil {
		t.Errorf("a preview its context stopped ended with %v", err)
	}
	if err := errors.Join(started.Close(), startedIn.Close()); err != nil {
		t.Fatal(err)
	}
	installCLI(t, "exit 3")
	err = localAdd().Shell(t.Context(), ShellOptions{})
	if status, ok := errors.AsType[*exec.ExitError](err); !ok || status.ExitCode() != 3 {
		t.Errorf("a shell that exited with 3 gave %v", err)
	}
}

func TestTheCLIRunsOnlyWhereTheSourceIs(t *testing.T) {
	for name, says := range map[string]string{"CONTAINER_ID": "no source", "LAZYCLOUD_DESCRIBE": "describes its apps"} {
		t.Run(name, func(t *testing.T) {
			newPlatform(t, nil)
			runs := installCLI(t, "")
			t.Setenv(name, "x")
			_, err := localAdd().app.Deploy(t.Context(), DeployOptions{})
			if err == nil || !strings.Contains(err.Error(), says) {
				t.Errorf("got %v", err)
			}
			if _, err := os.Stat(runs); err == nil {
				t.Error("the CLI ran")
			}
		})
	}
}

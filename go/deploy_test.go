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
	app.File = "cmd/shop/main.go"
	add := app.Function("add", func(context.Context, addInput) (int, error) { return 0, nil }, FunctionOptions{})
	chat := app.Realtime("chat", func(context.Context, string) (string, error) { return "", nil }, WebOptions{})
	worker := app.Pod("worker", PodOptions{})
	single := NewApp("site")
	single.File = app.File
	single.Function("index", nothing, FunctionOptions{})
	single.Pod("worker", PodOptions{})
	deployment := func(answer Deployment, err error) error {
		if err == nil && answer.App.Name != "shop" {
			err = errors.New("the deployment was not read")
		}
		return err
	}
	for want, act := range map[string]func(context.Context) error{
		"deploy cmd/shop/main.go:shop.* --source-root .. --prune --json": func(ctx context.Context) error {
			return deployment(app.Deploy(ctx, DeployOptions{SourceRoot: "..", Prune: true}))
		},
		"deploy cmd/shop/main.go:shop.pod.worker --json": func(ctx context.Context) error {
			return deployment(worker.Deploy(ctx, WorkloadDeployOptions{}))
		},
		"deploy cmd/shop/main.go:shop.* --prune --plan --json": func(ctx context.Context) error {
			plan, err := app.Plan(ctx, DeployOptions{Prune: true})
			if err == nil && plan.App != "shop" {
				err = errors.New("the plan was not read")
			}
			return err
		},
		"serve cmd/shop/main.go:site.*": func(ctx context.Context) error { return single.Serve(ctx, ServeOptions{}) },
		"serve cmd/shop/main.go:shop.web.chat --timeout 60 --sync-dir ..": func(ctx context.Context) error {
			return chat.Serve(ctx, ServeOptions{Timeout: time.Minute, SyncDir: ".."})
		},
		"shell cmd/shop/main.go:shop.function.add --sync-dir .": func(ctx context.Context) error {
			return add.Shell(ctx, ShellOptions{SyncDir: "."})
		},
		"shell --container-id c1": func(ctx context.Context) error { return Container{ID: "c1"}.Shell(ctx, ShellOptions{}) },
	} {
		newPlatform(t, nil)
		runs := installCLI(t, `case "$*" in *--plan*) echo '{"apps": [{"app": "shop"}]}';; *--json) echo '{"apps": [{"app": {"name": "shop"}, "releases": []}]}';; esac`)
		if err := act(t.Context()); err != nil {
			t.Errorf("%s: %v", want, err)
		}
		if ran, err := os.ReadFile(runs); err != nil || string(ran) != want+"|main\n" {
			t.Errorf("ran %q, %v, want %q", ran, err, want)
		}
	}
}

func nothing(context.Context, None) (None, error) { return None{}, nil }

func TestServingAnAppWithSeveralWorkloadsNamesThem(t *testing.T) {
	app := NewApp("shop")
	app.Function("tidy", nothing, FunctionOptions{})
	app.Endpoint("order", nothing, EndpointOptions{})
	app.Pod("worker", PodOptions{})
	if err := app.Serve(t.Context(), ServeOptions{}); err == nil || !strings.Contains(err.Error(), ": tidy, order;") {
		t.Fatalf("got %v", err)
	}
}

func TestACommandThatFailsSaysWhyOnceAndKeepsItsProgress(t *testing.T) {
	for name, test := range map[string]struct {
		script string
		want   error
	}{
		"with its error as JSON": {
			script: `echo '{"error": {"type": "conflict", "message": "taken", "hint": "wait"}}' >&2; exit 1`,
			want:   &CLIError{Command: "deploy cmd/math/main.go:math.*", Type: "conflict", Message: "taken", Hint: "wait"},
		},
		"while an image builds": {
			script: `echo '{"error": {"type": "image_build_failed", "message": "exit status 2"}}' >&2; exit 1`,
			want:   &ImageBuildError{Reason: "exit status 2"},
		},
		"without an error it can read": {
			script: `printf 'Traceback' >&2; exit 1`,
			want:   &CLIError{Command: "deploy cmd/math/main.go:math.*", Message: "building\nTraceback"},
		},
		"with an answer it cannot read": {
			script: `echo '['`,
			want:   &CLIError{Command: "deploy cmd/math/main.go:math.*", Message: "its answer cannot be read; update the CLI"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			newPlatform(t, nil)
			installCLI(t, "echo building >&2; "+test.script)
			var output strings.Builder
			_, err := localAdd().app.Deploy(WithRemoteOutput(t.Context(), &output), DeployOptions{})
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
	if err := localAdd().Serve(WithRemoteOutput(ctx, startedIn), ServeOptions{}); err != nil {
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

func TestADurationIsRoundedUpAndNeverBecomesNone(t *testing.T) {
	sandbox, platform := runningSandbox(t, map[string]route{
		"PUT /containers/{id}/keep-warm": done,
		"POST /instances":                replyJSON(container()),
		"POST /volumes/data/files/url":   replyJSON(map[string]any{"url": "u"}),
		"POST /artifacts/{id}/url":       replyJSON(map[string]any{"url": "u"}),
		"PUT /maps/m/entries/{key}":      replyJSON(map[string]any{"revision": "1"}),
	})
	runs := installCLI(t, "")
	app := localAdd().app
	saved := SavedArtifact{ID: taskNumber(5)}
	last := func(call string) string {
		if asked := platform.calls(call); len(asked) > 0 {
			return string(asked[len(asked)-1].body)
		}
		ran, _ := os.ReadFile(runs)
		return string(ran)
	}
	for name, test := range map[string]struct {
		act         func(ctx context.Context, of time.Duration) error
		call, sent  string
		zeroRefused bool
	}{
		"a sandbox's keep warm time": {act: sandbox.SetKeepWarm, call: "PUT /containers/" + sandbox.ID + "/keep-warm", sent: `"keep_warm_seconds":2`, zeroRefused: true},
		"a pod's keep warm time": {
			act: func(ctx context.Context, of time.Duration) error {
				_, err := app.Pod("web", PodOptions{}).Create(ctx, PodRun{ReleaseID: taskNumber(7), KeepWarm: &of})
				return err
			}, call: "POST /instances", sent: `"keep_warm_seconds":2`, zeroRefused: true,
		},
		"a preview's timeout": {
			act: func(ctx context.Context, of time.Duration) error { return app.Serve(ctx, ServeOptions{Timeout: of}) }, sent: "--timeout 2|",
		},
		"a map entry's lifetime": {
			act:  func(ctx context.Context, of time.Duration) error { return Map[int]{Name: "m"}.SetTTL(ctx, "k", 1, of) },
			call: "PUT /maps/m/entries/k", sent: `"ttl_seconds":2`,
		},
		"a volume file's URL": {
			act: func(ctx context.Context, of time.Duration) error {
				_, err := Volume{Name: "data"}.PresignedURL(ctx, "a", PresignOptions{Expires: of})
				return err
			}, call: "POST /volumes/data/files/url", sent: `"expires_seconds":2`,
		},
		"an artifact's URL": {
			act:  func(ctx context.Context, of time.Duration) error { _, err := saved.PublicURL(ctx, of); return err },
			call: "POST /artifacts/" + saved.ID + "/url", sent: `"expires_seconds":2`,
		},
	} {
		if err := test.act(t.Context(), 1001*time.Millisecond); err != nil || !strings.Contains(last(test.call), test.sent) {
			t.Errorf("%s of a second and a bit: %v, sent %s, want %s", name, err, last(test.call), test.sent)
		}
		if err := test.act(t.Context(), -time.Minute); err == nil {
			t.Errorf("%s below zero was accepted", name)
		}
		if err := test.act(t.Context(), 0); (err != nil) != test.zeroRefused {
			t.Errorf("%s of zero gave %v", name, err)
		}
	}
}

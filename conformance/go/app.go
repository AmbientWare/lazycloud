// Command conformance is the workloads every language's conformance app has,
// written in Go.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud-go"
)

var app = lazycloud.NewApp("conformance")

var (
	small    = lazycloud.Resources{CPU: 0.125, Memory: "256Mi"}
	warm     = new(time.Second)
	standard = lazycloud.FunctionOptions{Resources: small, KeepWarm: warm}
	once     = lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, Retries: new(0)}
)

func main() {
	lazycloud.Main(func(ctx context.Context) error {
		if len(os.Args) != 2 {
			return errors.New("name one part to run")
		}
		return json.MarshalWrite(os.Stdout, laptop[os.Args[1]](ctx))
	}, app)
}

// must fails the task, as an error these workloads do not expect should: the
// runner turns a panic into the task's failure.
func must[T any](value T, err error) T {
	check(err)
	return value
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func all[T any](values iter.Seq2[T, error]) []T {
	found := []T{}
	for value, err := range values {
		found = append(found, must(value, err))
	}
	return found
}

// Calls

type addition struct {
	A int `json:"a"`
	B int `json:"b" default:"2"`
}

var add = app.Function("add", func(_ context.Context, in addition) (int, error) {
	return in.A + in.B, nil
}, standard)

type optional struct {
	Required int  `json:"required"`
	Valued   int  `json:"valued" default:"3"`
	Nulled   *int `json:"nulled"`
}

var _ = app.Function("defaults", func(_ context.Context, in optional) ([]*int, error) {
	return []*int{&in.Required, &in.Valued, in.Nulled}, nil
}, standard)

type line struct {
	SKU      string  `json:"sku"`
	Quantity int     `json:"quantity"`
	Price    float64 `json:"price"`
}

type order struct {
	ID       string            `json:"id"`
	Lines    []line            `json:"lines"`
	PlacedAt time.Time         `json:"placed_at"`
	Note     *string           `json:"note"`
	Tags     map[string]string `json:"tags,omitzero"`
}

type orderInput struct {
	Order order `json:"order"`
}

func (o order) total() float64 {
	var total float64
	for _, line := range o.Lines {
		total += float64(line.Quantity) * line.Price
	}
	return total
}

type bill struct {
	Order    string            `json:"order"`
	Total    float64           `json:"total"`
	PlacedAt time.Time         `json:"placed_at"`
	Tags     map[string]string `json:"tags"`
	Note     *string           `json:"note"`
}

var _ = app.Function("receipt", func(_ context.Context, in orderInput) (bill, error) {
	return bill{Order: in.Order.ID, Total: in.Order.total(), PlacedAt: in.Order.PlacedAt, Tags: in.Order.Tags, Note: in.Order.Note}, nil
}, standard)

type text struct {
	Text string `json:"text"`
}

var speak = app.Function("speak", func(_ context.Context, in text) (lazycloud.None, error) {
	fmt.Println("said " + in.Text)
	fmt.Fprintln(os.Stderr, "warned "+in.Text)
	return lazycloud.None{}, nil
}, standard)

type message struct {
	Message string `json:"message"`
}

var fail = app.Function("fail", func(_ context.Context, in message) (lazycloud.None, error) {
	fmt.Println("about to fail")
	return lazycloud.None{}, errors.New(in.Message)
}, once)

type position struct {
	Index int `json:"index"`
}

var _ = app.Function("pick", func(_ context.Context, in position) (int, error) {
	return []int{10, 20, 30}[in.Index], nil
}, once)

type exit struct {
	Code int `json:"code"`
}

var _ = app.Function("crash", func(_ context.Context, in exit) (lazycloud.None, error) {
	os.Exit(in.Code)
	return lazycloud.None{}, nil
}, once)

var _ = app.Function("identity", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	task := lazycloud.TaskID(ctx)
	_, credential := os.LookupEnv("LAZYCLOUD_TOKEN")
	return map[string]bool{
		"task": task != "", "root": lazycloud.RootTaskID(ctx) == task, "credential": credential,
	}, nil
}, standard)

// gate opens once three calls stand at it.
var gate = func() *sync.WaitGroup {
	var waiting sync.WaitGroup
	waiting.Add(3)
	return &waiting
}()

type person struct {
	Name string `json:"name"`
}

var _ = app.Function("meet", func(ctx context.Context, in person) (string, error) {
	fmt.Fprintln(lazycloud.Output(ctx), in.Name+" arrived")
	gate.Done()
	gate.Wait()
	fmt.Fprintln(lazycloud.Output(ctx), in.Name+" left")
	fmt.Fprintln(lazycloud.ErrorOutput(ctx), in.Name+" waved")
	return in.Name, nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Concurrency: 3, InProcess: true,
	Autoscaler: &lazycloud.Autoscaler{MaxContainers: 1, TasksPerContainer: 3},
})

// Hooks and retries

var (
	started  []lazycloud.StartupContext
	attempts sync.Map
)

func onStart(_ context.Context, startup lazycloud.StartupContext) error {
	started = append(started, startup)
	return nil
}

func report(hook string) []lazycloud.AttemptHook {
	return []lazycloud.AttemptHook{func(ctx context.Context, attempt lazycloud.AttemptContext) error {
		attempts.Store(attempt.TaskID, attempt.Attempt)
		problem := "none"
		if attempt.Err != nil {
			problem = attempt.Err.Error()
		}
		known := attempt.Workspace != "" && attempt.ContainerID != "" && attempt.ContainerHostname != ""
		own := attempt.RootTaskID == attempt.TaskID && attempt.ParentTaskID == ""
		_, err := fmt.Fprintf(lazycloud.Output(ctx), "%s %d/%d error=%s retrying=%t own=%t known=%t\n",
			hook, attempt.Attempt, attempt.MaxAttempts, problem, attempt.Retrying, own, known)
		return err
	}}
}

type unsteadiness struct {
	Failures int `json:"failures"`
}

var _ = app.Function("unsteady", func(ctx context.Context, in unsteadiness) (string, error) {
	number, _ := attempts.Load(lazycloud.TaskID(ctx))
	attempt := number.(int)
	if attempt <= in.Failures {
		return "", fmt.Errorf("attempt %d fails", attempt)
	}
	return fmt.Sprintf("attempt %d succeeds", attempt), nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Retries: new(1), OnStart: []lazycloud.StartHook{onStart},
	Hooks: lazycloud.Hooks{
		OnRunning: report("on_running"), OnSuccess: report("on_success"), OnError: report("on_error"),
		OnRetry: report("on_retry"), OnFailure: report("on_failure"), OnFinish: report("on_finish"),
	},
})

var _ = app.Function("persistent", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	fmt.Println("tried")
	return lazycloud.None{}, errors.New("never works")
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, RetryDelay: 10 * time.Millisecond})

var _ = app.Function("hooked", func(context.Context, lazycloud.None) (string, error) {
	return "unharmed", nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm,
	Hooks: lazycloud.Hooks{OnSuccess: []lazycloud.AttemptHook{func(context.Context, lazycloud.AttemptContext) error {
		return errors.New("the hook is broken")
	}}},
})

var _ = app.Function("prepared", func(context.Context, lazycloud.None) (map[string]bool, error) {
	if len(started) != 1 {
		return nil, fmt.Errorf("the start hook ran %d times", len(started))
	}
	return map[string]bool{
		"workspace": started[0].Workspace != "", "container": started[0].ContainerID != "",
		"hostname": started[0].ContainerHostname != "", "handler": started[0].Handler != "",
	}, nil
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, OnStart: []lazycloud.StartHook{onStart}})

// Calls between functions

var _ = app.Function("lineage", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	child := must(parentage.Spawn(ctx, lazycloud.None{}))
	seen := must(child.Get(ctx))
	submitted := must(must(lazycloud.Deployments{App: "conformance"}.Submit(ctx, "parentage", nil)).Get(ctx))
	var under map[string]string
	check(json.Unmarshal(submitted, &under))
	return map[string]bool{
		"root": seen["root"] == lazycloud.TaskID(ctx), "task": seen["task"] == child.ID(), "submitted": under["root"] == lazycloud.TaskID(ctx),
	}, nil
}, standard)

var parentage = app.Function("parentage", func(ctx context.Context, _ lazycloud.None) (map[string]string, error) {
	return map[string]string{"task": lazycloud.TaskID(ctx), "root": lazycloud.RootTaskID(ctx)}, nil
}, standard)

var _ = app.Function("calls", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	spawned := must(add.Spawn(ctx, addition{A: 1, B: 1}))
	first := must(spawned.Get(ctx))
	chained := must(add.SpawnArgs(ctx, lazycloud.Args{"a": spawned, "b": must(add.Spawn(ctx, addition{A: 3, B: 4}))}))
	again := must(spawned.Rerun(ctx))
	reached := must(lazycloud.TaskFromID(ctx, spawned.ID()))
	broken := must(fail.Spawn(ctx, message{Message: "deliberate"}))
	raised := ""
	if _, err := broken.Get(ctx); err != nil {
		if remote, ok := errors.AsType[*lazycloud.RemoteTaskError](err); ok {
			raised = remote.Message
		}
	}
	var logged []string
	for _, entry := range all(broken.Logs(ctx, lazycloud.LogQuery{})) {
		logged = append(logged, fmt.Sprintf("%s: %s", entry.Stream, entry.Data))
	}
	return map[string]any{
		"remote":       must(add.Remote(ctx, addition{A: 20, B: 22})),
		"local":        must(add.Local(ctx, addition{A: 2, B: 3})),
		"spawned":      first,
		"chained":      must(chained.Get(ctx)),
		"mapped":       all(add.Map(ctx, []addition{{A: 1, B: 1}, {A: 2, B: 2}, {A: 3, B: 2}})),
		"spawn_mapped": must(lazycloud.Gather(ctx, must(add.SpawnMap(ctx, []addition{{A: 4, B: 4}, {A: 5, B: 2}}))...)),
		"rerun":        []any{must(again.Get(ctx)), again.ID() != spawned.ID()},
		"from_id":      must(reached.Wait(ctx)).Task.Status,
		"finished":     must(spawned.Result(ctx)).Err() == nil,
		"failed":       []any{must(broken.Result(ctx)).Task.Status, raised},
		"output":       must(broken.Output(ctx)),
		"logs":         logged[:1],
	}, nil
}, standard)

var _ = app.Function("cancelling", func(ctx context.Context, _ lazycloud.None) (string, error) {
	call := must(waitForever.Spawn(ctx, lazycloud.None{}))
	must(call.Cancel(ctx))
	return string(must(call.Wait(ctx)).Task.Status), nil
}, standard)

var waitForever = app.Function("wait_forever", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
	<-ctx.Done()
	return lazycloud.None{}, ctx.Err()
}, standard)

var _ = app.Function("watching", func(ctx context.Context, _ lazycloud.None) (bool, error) {
	var seen []string
	watched := lazycloud.WithProgress(ctx, func(pending lazycloud.PendingProgress) { seen = append(seen, pending.TaskID) })
	call := must(woken.Spawn(watched, lazycloud.None{}))
	must(call.Get(watched))
	return slices.Contains(seen, call.ID()), nil
}, standard)

var woken = app.Function("woken", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	return lazycloud.None{}, nil
}, standard)

type outgoing struct {
	Target string `json:"target"`
	Name   string `json:"name"`
	A      int    `json:"a"`
	B      int    `json:"b"`
}

var _ = app.Function("call_out", func(ctx context.Context, in outgoing) (any, error) {
	return must(lazycloud.Deployments{App: in.Target}.Submit(ctx, in.Name, lazycloud.Args{"a": in.A, "b": in.B})).Get(ctx)
}, standard)

type clock struct {
	Name string `json:"name" default:"\"clock\""`
}

var _ = app.Function("tick", func(_ context.Context, in clock) (string, error) {
	return in.Name + " ticked", nil
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, Cron: "@yearly"})

// Containers and images

var (
	worker = app.Pod("worker", lazycloud.PodOptions{Resources: small, Command: []string{"sleep", "infinity"}})
	held   = app.Pod("held", lazycloud.PodOptions{Resources: small, Command: []string{"sleep", "infinity"}})

	scratch = app.Sandbox("scratch", lazycloud.SandboxOptions{Resources: small, Ports: []int{8000}})
)

var _ = app.Function("images", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	// Its own image: the platforms under test share a registry.
	image := &lazycloud.Image{Commands: []string{"echo " + lazycloud.TaskID(ctx) + " > /built"}}
	before := must(image.Verify(ctx))
	built := must(image.Build(ctx))
	after := must(image.Verify(ctx))
	listed := slices.ContainsFunc(all(lazycloud.Images(ctx)), func(info lazycloud.ImageInfo) bool { return info.ID == built.ID })
	byID := &lazycloud.Image{ID: built.ID}
	reused := must(byID.Verify(ctx))
	check(image.Delete(ctx))
	return map[string]any{
		"before":  []bool{before.Valid, before.Ready},
		"after":   after.Ready,
		"listed":  listed,
		"reused":  reused.Ready,
		"deleted": !must(byID.Verify(ctx)).Valid,
	}, nil
}, standard)

var _ = app.Function("default_image", func(context.Context, lazycloud.None) (map[string]bool, error) {
	_, err := os.Stat("/etc/ssl/certs/ca-certificates.crt")
	return map[string]bool{"linux": runtime.GOOS == "linux", "certificates": err == nil}, nil
}, standard)

// Deployments

var _ = app.Endpoint("spare", func(context.Context, lazycloud.None) (string, error) {
	return "spare", nil
}, lazycloud.EndpointOptions{Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Route: "/spare"})

func deployed(ctx context.Context, name string) bool {
	return slices.ContainsFunc(all(lazycloud.Deployments{App: "conformance"}.List(ctx)),
		func(info lazycloud.WorkloadInfo) bool { return info.Name == name })
}

var _ = app.Function("deployments", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	workloads := lazycloud.Deployments{App: "conformance"}
	spare := must(workloads.Get(ctx, "spare"))
	stopped := must(workloads.Stop(ctx, "spare"))
	begun := must(workloads.Start(ctx, "spare"))
	must(workloads.Delete(ctx, "spare"))
	return map[string]any{
		"listed":  deployed(ctx, "add"),
		"got":     []any{spare.Name, spare.Kind, spare.Version},
		"stopped": stopped.State,
		"started": begun.State,
		"deleted": !deployed(ctx, "spare"),
	}, nil
}, standard)

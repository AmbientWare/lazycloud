// Command conformance is the workloads every language's conformance app has,
// written in Go.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/AmbientWare/lazycloud-go"
)

var (
	app      = lazycloud.NewApp("conformance")
	released = lazycloud.NewApp("conformance_release")
)

var (
	small    = lazycloud.Resources{CPU: 0.125, Memory: "256Mi"}
	warm     = new(time.Second)
	standard = lazycloud.FunctionOptions{Resources: small, KeepWarm: warm}
	once     = lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, Retries: new(0)}
)

func init() {
	told := func() bool {
		_, err := os.Stat("crash_on_load")
		return err == nil
	}
	if !told() || lazycloud.IsLocal() {
		return
	}
	for told() {
		time.Sleep(10 * time.Millisecond)
	}
	panic("told to crash")
}

const greeting = "hello"

func main() {
	lazycloud.Main(func(ctx context.Context) error {
		if len(os.Args) < 2 {
			return errors.New("name a part to run")
		}
		return json.MarshalWrite(os.Stdout, laptop[os.Args[1]](ctx))
	}, app, released)
}

func must[T any](value T, err error) T {
	check(err)
	return value
}

func isA[E error](err error) bool {
	_, found := errors.AsType[E](err)
	return found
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

type addition struct {
	A int `json:"a"`
	B int `json:"b" default:"2"`
}

var add = app.Function("add", func(_ context.Context, in addition) (int, error) {
	return in.A + in.B, nil
}, standard)

type number struct {
	N int `json:"n"`
}

var step = released.Function("add", func(_ context.Context, in number) (int, error) { return in.N + 1, nil }, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Environment: lazycloud.Environment{Secrets: strings.Fields(os.Getenv("CONFORMANCE_LACKING"))},
})

type optional struct {
	Required int  `json:"required"`
	Valued   int  `json:"valued" default:"3"`
	Nulled   *int `json:"nulled"`
}

var _ = app.Function("defaults", func(_ context.Context, in optional) ([]*int, error) {
	return []*int{&in.Required, &in.Valued, in.Nulled}, nil
}, standard)

type amounts struct {
	Start  int   `json:"start" args:"position"`
	Values []int `json:"values" args:"rest"`
	Scale  int   `json:"scale" default:"1"`
}

var _ = app.Function("tally", func(_ context.Context, in amounts) (int, error) {
	sum := in.Start
	for _, value := range in.Values {
		sum += value
	}
	return sum * in.Scale, nil
}, standard)

type given struct {
	Whole  *int                `json:"whole,omitzero"`
	Number *float64            `json:"number,omitzero"`
	Flag   *bool               `json:"flag,omitzero"`
	Word   *string             `json:"word,omitzero"`
	Day    *lazycloud.Date     `json:"day,omitzero"`
	At     *time.Time          `json:"at,omitzero"`
	Clock  *lazycloud.DateTime `json:"clock,omitzero"`
	Key    *uuid.UUID          `json:"key,omitzero"`
	Tags   *[]string           `json:"tags,omitzero"`
}

var _ = app.Function("read", func(_ context.Context, in given) (map[string]any, error) {
	found := map[string]any{}
	return found, json.Unmarshal(must(json.Marshal(in)), &found)
}, standard)

type upload struct {
	File lazycloud.File `json:"file"`
}

var _ = app.Function("contents", func(_ context.Context, in upload) (string, error) {
	return hex.EncodeToString(in.File.Data), nil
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
	Priority string            `json:"priority" default:"low" schema:"enum=low|high"`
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
	Priority string            `json:"priority"`
	Note     *string           `json:"note"`
}

var _ = app.Function("receipt", func(_ context.Context, in orderInput) (bill, error) {
	return bill{
		Order: in.Order.ID, Total: in.Order.total(), PlacedAt: in.Order.PlacedAt, Tags: in.Order.Tags, Priority: in.Order.Priority, Note: in.Order.Note,
	}, nil
}, standard)

type payment struct {
	Type    string          `json:"type" schema:"enum=card|transfer"`
	Expires *lazycloud.Date `json:"expires,omitzero"`
}

type paymentInput struct {
	Payment payment `json:"payment"`
}

var _ = app.Function("pay", func(_ context.Context, in paymentInput) (payment, error) { return in.Payment, nil }, standard)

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

var _ = app.Function("garbled", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	return lazycloud.None{}, errors.New("bad \xff output")
}, once)

type position struct {
	Index int `json:"index"`
}

var pick = app.Function("pick", func(_ context.Context, in position) (int, error) {
	return []int{10, 20, 30}[in.Index], nil
}, once)

var _ = app.Function("opaque", func(context.Context, lazycloud.None) (any, error) { return func() {}, nil }, once)

var _ = app.Function("hidden_bytes", func(context.Context, lazycloud.None) (any, error) {
	return map[string]any{"thumbnails": []any{[]byte("raw")}}, nil
}, once)

type exit struct {
	Code int `json:"code"`
}

var _ = app.Function("crash", func(_ context.Context, in exit) (lazycloud.None, error) {
	os.Exit(in.Code)
	return lazycloud.None{}, nil
}, once)

var _ = app.Function("identity", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	task := lazycloud.CurrentTaskID(ctx)
	_, credential := os.LookupEnv("LAZYCLOUD_TOKEN")
	return map[string]bool{
		"task": task != "", "root": lazycloud.CurrentRootTaskID(ctx) == task, "credential": credential,
	}, nil
}, standard)

func gathering(callers int) func() {
	var waiting sync.WaitGroup
	waiting.Add(callers)
	return func() {
		waiting.Done()
		waiting.Wait()
	}
}

var everybody = gathering(3)

type person struct {
	Name string `json:"name"`
}

var _ = app.Function("meet", func(ctx context.Context, in person) (string, error) {
	fmt.Fprintln(lazycloud.Output(ctx), in.Name+" arrived")
	everybody()
	fmt.Fprintln(lazycloud.Output(ctx), in.Name+" left")
	fmt.Fprintln(lazycloud.ErrorOutput(ctx), in.Name+" waved")
	return in.Name, nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Concurrency: 3, InProcess: true,
	Autoscaler: &lazycloud.Autoscaler{MaxContainers: new(1), TasksPerContainer: 3},
})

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
		_, err := fmt.Fprintf(lazycloud.Output(ctx), "%s %d/%d error=%s retrying=%t own=%t known=%t timed=%t\n",
			hook, attempt.Attempt, attempt.MaxAttempts, problem, attempt.Retrying, own, known, attempt.Duration > 0)
		return err
	}}
}

type unsteadiness struct {
	Failures int `json:"failures"`
}

var _ = app.Function("unsteady", func(ctx context.Context, in unsteadiness) (string, error) {
	number, _ := attempts.Load(lazycloud.CurrentTaskID(ctx))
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

var _ = app.Function("awaited", func(_ context.Context, in upload) (string, error) {
	return hex.EncodeToString(in.File.Data), nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Retries: new(1), RetryDelay: 10 * time.Millisecond,
	Hooks: lazycloud.Hooks{OnRunning: report("on_running")},
})

var _ = app.Function("persistent", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	fmt.Println("tried")
	return lazycloud.None{}, errors.New("never works")
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, RetryDelay: 10 * time.Millisecond})

var _ = app.Function("limited", func(ctx context.Context, _ lazycloud.None) (bool, error) {
	deadline, set := ctx.Deadline()
	// The platform's clock sets the deadline and this machine's reads it.
	left := time.Until(deadline)
	return set && left > 0 && left < time.Hour+time.Minute, nil
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, Timeout: time.Hour})

var timeouts = &lazycloud.RetryPolicy{MaxAttempts: 2, RetryOn: []lazycloud.RetryKind{lazycloud.RetryTimeout}}

var _ = app.Function("selective", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	fmt.Println("tried")
	return lazycloud.None{}, errors.New("not again")
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, RetryPolicy: timeouts,
	Hooks: lazycloud.Hooks{OnError: report("on_error"), OnRetry: report("on_retry"), OnFailure: report("on_failure")},
})

var _ = app.Function("late", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
	fmt.Println("tried")
	<-ctx.Done()
	return lazycloud.None{}, ctx.Err()
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, RetryPolicy: timeouts, Timeout: time.Second})

var _ = app.Function("hooked", func(context.Context, lazycloud.None) (string, error) {
	return "unharmed", nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm,
	Hooks: lazycloud.Hooks{OnSuccess: append([]lazycloud.AttemptHook{func(context.Context, lazycloud.AttemptContext) error {
		panic("the hook is broken")
	}}, report("on_success")...)},
})

var _ = app.Function("unready", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	return lazycloud.None{}, nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm, Retries: new(0),
	OnStart: []lazycloud.StartHook{func(context.Context, lazycloud.StartupContext) error { return errors.New("no model") }},
})

func socketsOfAChild(ctx context.Context) (map[string]int, error) {
	script := "env | grep -c ^LAZYCLOUD_.*_FD=; ls -l /proc/self/fd | grep -c socket:"
	// grep -c exits 1 when it counts nothing.
	seen, _ := exec.CommandContext(ctx, "sh", "-c", script).Output()
	var named, open int
	_, err := fmt.Sscan(string(seen), &named, &open)
	return map[string]int{"named": named, "open": open}, err
}

var _ = app.Function("child", func(ctx context.Context, _ lazycloud.None) (map[string]int, error) { return socketsOfAChild(ctx) }, standard)

var _ = app.Function("prepared", func(context.Context, lazycloud.None) (map[string]bool, error) {
	if len(started) != 1 {
		return nil, fmt.Errorf("the start hook ran %d times", len(started))
	}
	return map[string]bool{
		"workspace": started[0].Workspace != "", "container": started[0].ContainerID != "",
		"hostname": started[0].ContainerHostname != "", "handler": started[0].Handler != "",
	}, nil
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, OnStart: []lazycloud.StartHook{onStart}})

var _ = app.Function("lineage", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	child := must(parentage.Spawn(ctx, lazycloud.None{}))
	seen := must(child.Get(ctx))
	submitted := must(must(lazycloud.Workloads{App: "conformance"}.Submit(ctx, "parentage", lazycloud.Args{})).Get(ctx))
	var under map[string]string
	check(json.Unmarshal(submitted, &under))
	return map[string]bool{
		"root": seen["root"] == lazycloud.CurrentTaskID(ctx), "parent": *must(child.Info(ctx)).ParentTaskID == lazycloud.CurrentTaskID(ctx), "task": seen["task"] == child.ID(), "submitted": under["root"] == lazycloud.CurrentTaskID(ctx),
	}, nil
}, standard)

var parentage = app.Function("parentage", func(ctx context.Context, _ lazycloud.None) (map[string]string, error) {
	return map[string]string{"task": lazycloud.CurrentTaskID(ctx), "root": lazycloud.CurrentRootTaskID(ctx)}, nil
}, standard)

type grouped struct {
	Groups map[string][]int `json:"groups"`
}

var addGroups = app.Function("add_groups", func(_ context.Context, in grouped) (int, error) {
	total := 0
	for _, group := range in.Groups {
		for _, value := range group {
			total += value
		}
	}
	return total, nil
}, standard)

var ghost = lazycloud.NewApp("conformance_absent").Function("ghost", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	return lazycloud.None{}, nil
}, lazycloud.FunctionOptions{})

var _ = app.Function("uncalled", func(ctx context.Context, _ lazycloud.None) (bool, error) {
	_, err := ghost.Spawn(ctx, lazycloud.None{})
	return isA[*lazycloud.FunctionNotDeployedError](err), nil
}, standard)

var _ = app.Function("calls", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	spawned := must(add.Spawn(ctx, addition{A: 1, B: 1}))
	first := must(spawned.Get(ctx))
	other := must(add.Spawn(ctx, addition{A: 3, B: 4}))
	chained := must(add.SpawnArgs(ctx, lazycloud.Args{"a": spawned, "b": other}))
	nested := must(addGroups.SpawnArgs(ctx, lazycloud.Args{"groups": map[string][]any{"both": {spawned, other}, "again": {spawned}}}))
	again := must(spawned.Rerun(ctx))
	reached := must(lazycloud.TaskFromID(ctx, spawned.ID()))
	broken := must(fail.Spawn(ctx, message{Message: "deliberate"}))
	raised, line := "", ""
	if _, err := broken.Get(ctx); err != nil {
		if remote, ok := errors.AsType[*lazycloud.RemoteTaskError](err); ok {
			raised, line = remote.Message, err.Error()
		}
	}
	named := strings.HasPrefix(line, "task "+broken.ID()+" failed: ") && strings.HasSuffix(line, "deliberate")
	var logged []string
	for _, entry := range all(broken.Logs(ctx, lazycloud.LogQuery{})) {
		logged = append(logged, fmt.Sprintf("%s: %s", entry.Stream, entry.Data))
	}
	return map[string]any{
		"remote":       must(add.Remote(ctx, addition{A: 20, B: 22})),
		"local":        must(add.Local(ctx, addition{A: 2, B: 3})),
		"spawned":      first,
		"chained":      must(chained.Get(ctx)),
		"nested":       must(nested.Get(ctx)),
		"mapped":       all(add.Map(ctx, []addition{{A: 1, B: 1}, {A: 2, B: 2}, {A: 3, B: 2}})),
		"spawn_mapped": must(lazycloud.Gather(ctx, must(add.SpawnMap(ctx, []addition{{A: 4, B: 4}, {A: 5, B: 2}}))...)),
		"rerun":        []any{must(again.Get(ctx)), again.ID() != spawned.ID()},
		"from_id":      must(reached.Wait(ctx)).Task.Status,
		"finished":     must(spawned.Result(ctx)).Err() == nil,
		"failed":       []any{must(broken.Result(ctx)).Task.Status, raised, named && !strings.Contains(line, "\n")},
		"output":       must(broken.Output(ctx)),
		"logs":         logged[:1],
	}, nil
}, standard)

var _ = app.Function("failures", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	inputs := []position{{Index: 0}, {Index: 7}, {Index: 2}}
	var mapped []any
	for value, err := range pick.Map(ctx, inputs) {
		if _, failed := errors.AsType[*lazycloud.RemoteTaskError](err); failed {
			mapped = append(mapped, "failed")
			continue
		}
		mapped = append(mapped, must(value, err))
	}
	_, err := lazycloud.Gather(ctx, must(pick.SpawnMap(ctx, inputs))...)
	_, failed := errors.AsType[*lazycloud.RemoteTaskError](err)
	return map[string]any{"mapped": mapped, "gather_failed": failed}, nil
}, standard)

var endings = lazycloud.Map[int]{Name: "conformance/endings"}

var countEnding = []lazycloud.StopHook{
	func(context.Context, lazycloud.StartupContext) error { return errors.New("the hook is broken") },
	func(ctx context.Context, stopping lazycloud.StartupContext) error {
		before, _, err := endings.Get(ctx, stopping.ContainerID)
		return errors.Join(err, endings.Set(ctx, stopping.ContainerID, before+1))
	},
}

var parting = app.Function("parting", func(context.Context, lazycloud.None) (lazycloud.None, error) {
	fmt.Println("working")
	return lazycloud.None{}, nil
}, lazycloud.FunctionOptions{
	Resources: small, KeepWarm: warm,
	OnStop: countEnding,
})

var _ = app.Function("leaving", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	call := must(parting.Spawn(ctx, lazycloud.None{}))
	must(call.Get(ctx))
	container := lazycloud.Container{ID: *must(call.Info(ctx)).ContainerID}
	var output bytes.Buffer
	must(container.Attach(lazycloud.WithRemoteOutput(ctx, &output), lazycloud.AttachOptions{}))
	return map[string]any{"output": output.String(), "stopped": orNull(endings.Get(ctx, container.ID))}, nil
}, standard)

var _ = app.Function("cancelling", func(ctx context.Context, _ lazycloud.None) (string, error) {
	call := must(waitForever.Spawn(ctx, lazycloud.None{}))
	must(call.Cancel(ctx))
	if _, err := call.Get(ctx); !isA[*lazycloud.TaskCancelledError](err) {
		return "not cancelled", err
	}
	return string(must(call.Wait(ctx)).Task.Status), nil
}, standard)

var waitForever = app.Function("wait_forever", func(ctx context.Context, _ lazycloud.None) (lazycloud.None, error) {
	<-ctx.Done()
	return lazycloud.None{}, ctx.Err()
}, standard)

var _ = app.Function("watching", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	var seen []lazycloud.PendingProgress
	told := lazycloud.CurrentTaskID(ctx)
	watched := lazycloud.WithProgress(ctx, func(pending lazycloud.PendingProgress) {
		seen = append(seen, pending)
		check(watchers.Set(ctx, told, true))
	})
	call := must(woken.SpawnArgs(watched, lazycloud.Args{"told": must(watcherTold.Spawn(ctx, watcher{Name: told}))}))
	must(call.Get(watched))
	first, last := seen[0], seen[len(seen)-1]
	return map[string]bool{
		"told": first.TaskID == call.ID() && first.Reason != "", "cleared": last.TaskID == call.ID() && last.Reason == "",
	}, nil
}, standard)

type watcher struct {
	Name string `json:"name"`
}

var (
	watchers = lazycloud.Map[bool]{Name: "conformance/watchers"}

	// A call that depends on this one stays queued until its caller was told
	// why, however slowly the caller gets to waiting.
	watcherTold = app.Function("watcher_told", func(ctx context.Context, in watcher) (bool, error) {
		for !must(watchers.Has(ctx, in.Name)) {
			time.Sleep(10 * time.Millisecond)
		}
		return true, nil
	}, standard)
)

type wake struct {
	Told bool `json:"told"`
}

var woken = app.Function("woken", func(_ context.Context, in wake) (bool, error) { return in.Told, nil }, standard)

var _ = app.Function("exchange", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	held := map[string]any{"count": 3.0, "ratio": 0.5, "none": nil, "words": []any{"é", "✓"}}
	values, jobs := lazycloud.Map[any]{Name: "conformance/exchange"}, lazycloud.Queue[any]{Name: "conformance/exchange"}
	check(values.Set(ctx, "mine", held))
	check(jobs.Put(ctx, held))
	answer := must(lazycloud.Workloads{App: "conformance_reference"}.Submit(ctx, "answer", lazycloud.Positional{"conformance/exchange"}))
	var seen []any
	check(json.Unmarshal(must(answer.Get(ctx)), &seen))
	return map[string]any{
		"seen": reflect.DeepEqual(seen, []any{held, held}), "value": orNull(values.Get(ctx, "theirs")), "job": orNull(jobs.Pop(ctx)),
	}, nil
}, standard)

type clock struct {
	Name string `json:"name" default:"clock"`
}

var _ = app.Function("tick", func(_ context.Context, in clock) (string, error) {
	return in.Name + " ticked", nil
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, Cron: "@yearly"})

var (
	worker = app.Pod("worker", lazycloud.PodOptions{Resources: small, Command: []string{"sleep", "infinity"}})
	held   = app.Pod("held", lazycloud.PodOptions{Resources: small, Command: []string{"sleep", "infinity"}})

	scratch = app.Sandbox("scratch", lazycloud.SandboxOptions{Resources: small, Ports: []int{8000}})
	// The part that saves an image sets the variable before it creates the copy.
	replica = app.Sandbox("copy", lazycloud.SandboxOptions{Resources: small, Image: &lazycloud.Image{ID: os.Getenv(savedImage)}})
)

var _ = app.Function("images", func(ctx context.Context, _ lazycloud.None) (map[string]any, error) {
	image := &lazycloud.Image{Commands: []string{"echo " + lazycloud.CurrentTaskID(ctx) + " > /built"}}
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

var _ = app.Function("broken_image", func(ctx context.Context, _ lazycloud.None) (map[string]bool, error) {
	_, err := (&lazycloud.Image{Commands: []string{"echo no such tool >&2; exit 9"}}).Build(ctx)
	failure, failed := errors.AsType[*lazycloud.ImageBuildError](err)
	return map[string]bool{"built": err == nil, "why": failed && failure.Reason != ""}, nil
}, standard)

var _ = app.Function("default_image", func(context.Context, lazycloud.None) (map[string]bool, error) {
	_, err := os.Stat("/etc/ssl/certs/ca-certificates.crt")
	return map[string]bool{"linux": runtime.GOOS == "linux", "certificates": err == nil}, nil
}, standard)

const savedImage = "CONFORMANCE_SAVED_IMAGE"

var editions = lazycloud.Environment{Env: map[string]string{"EDITION": cmp.Or(os.Getenv("CONFORMANCE_EDITION"), "first")}}

var spare = app.Function("spare", func(context.Context, lazycloud.None) (string, error) {
	return os.Getenv("EDITION"), nil
}, lazycloud.FunctionOptions{Resources: small, KeepWarm: warm, Environment: editions})

var edition = app.Endpoint("edition", func(context.Context, lazycloud.None) (string, error) {
	return os.Getenv("EDITION"), nil
}, lazycloud.EndpointOptions{
	Resources: small, HTTPOptions: lazycloud.HTTPOptions{KeepWarm: warm}, Methods: []string{http.MethodGet}, Environment: editions,
})

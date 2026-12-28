package lazycloud

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/runnerproto"
)

const (
	runnerEnv = "LAZYCLOUD_RUNNER_FD"
	httpEnv   = "LAZYCLOUD_HTTP_FD"

	loadFailedExit    = 1
	protocolErrorExit = 2
	terminatedExit    = 128 + int(syscall.SIGTERM)

	maxErrorTextBytes = 256 << 10
)

const (
	onStart   = "on_start"
	onRunning = "on_running"
	onSuccess = "on_success"
	onError   = "on_error"
	onRetry   = "on_retry"
	onFailure = "on_failure"
	onFinish  = "on_finish"
	onStop    = "on_stop"
)

func handlerName(app string, kind WorkloadKind, name string) string {
	return fmt.Sprintf("%s.%s.%s", app, kind, name)
}

func hookName(handler, event string, position int) string {
	return fmt.Sprintf("%s.%s.%d", handler, event, position)
}

type runnable struct {
	call    handlerCall
	serve   http.Handler
	onStart []StartHook
	onStop  []StopHook
	hooks   Hooks
}

func (f *Function[In, Out]) runnable() runnable {
	return runnable{call: callOf(f.handler), onStart: f.options.OnStart, onStop: f.options.OnStop, hooks: f.options.Hooks}
}

func (e *Endpoint[In, Out]) runnable() runnable {
	return runnable{call: callOf(e.handler), onStart: e.options.OnStart, onStop: e.options.OnStop}
}

func (w *Web) runnable() runnable {
	return runnable{serve: w.handler, onStart: w.options.OnStart, onStop: w.options.OnStop}
}

func (r *Realtime[In, Out]) runnable() runnable {
	return runnable{serve: realtimeHandler(r.handler), onStart: r.options.OnStart, onStop: r.options.OnStop}
}

func findRunnable(apps []*App, handler string) (runnable, error) {
	for _, app := range apps {
		for _, w := range app.workloads {
			kind, name := w.identity()
			if loaded, ok := w.(interface{ runnable() runnable }); ok && handlerName(app.name, kind, name) == handler {
				return loaded.runnable(), nil
			}
		}
	}
	return runnable{}, fmt.Errorf("this program registers no handler %s", handler)
}

type connection struct {
	socket  net.Conn
	sending sync.Mutex
}

func (c *connection) send(header any, payload []byte) error {
	c.sending.Lock()
	defer c.sending.Unlock()
	return runnerproto.Write(c.socket, header, payload) //nolint:wrapcheck // Names its step.
}

func (c *connection) loadFailed(err error) (int, error) {
	return loadFailedExit, c.send(runnerproto.LoadFailed{Type: runnerproto.LoadFailedTypeLoadFailed, Error: runnerError(err)}, nil)
}

func serveRunner(apps []*App) int {
	// A subprocess holding either socket would keep it open after this process
	// ends, so both leave the environment and close on exec before user code
	// can start one.
	socket, socketErr := inheritedConnection()
	listener, listenErr := inheritedListener()
	if socketErr != nil {
		fmt.Fprintln(os.Stderr, "lazycloud runner:", socketErr)
		return protocolErrorExit
	}
	routeLogs()
	code, err := serve(&connection{socket: socket}, apps, listener, listenErr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "lazycloud runner:", err)
		return protocolErrorExit
	}
	return code
}

func inheritedConnection() (net.Conn, error) {
	file, err := inherited(runnerEnv)
	if err != nil {
		return nil, err
	}
	socket, err := net.FileConn(file)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("%s is not a socket descriptor: %w", runnerEnv, err)
	}
	if network := socket.LocalAddr().Network(); network != "unix" && network != "tcp" {
		return nil, fmt.Errorf("%s is a %s socket, not a stream", runnerEnv, network)
	}
	return socket, nil
}

func inheritedListener() (net.Listener, error) {
	file, err := inherited(httpEnv)
	if err != nil {
		return nil, err
	}
	// The listener is a duplicate that closes on exec.
	listener, err := net.FileListener(file)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("%s is not a listening socket: %w", httpEnv, err)
	}
	return listener, nil
}

func inherited(name string) (*os.File, error) {
	value := os.Getenv(name)
	if err := os.Unsetenv(name); err != nil {
		return nil, fmt.Errorf("unset %s: %w", name, err)
	}
	descriptor, err := strconv.ParseUint(value, 10, 31)
	if err != nil {
		return nil, fmt.Errorf("%s=%q is not a descriptor", name, value)
	}
	return os.NewFile(uintptr(descriptor), name), nil
}

func serve(c *connection, apps []*App, listener net.Listener, listenErr error) (int, error) {
	message, _, err := runnerproto.Read(c.socket)
	if errors.Is(err, io.EOF) {
		return 0, nil
	}
	if err != nil {
		return 0, err //nolint:wrapcheck // Names its step.
	}
	load, ok := message.(*runnerproto.Load)
	if !ok {
		return 0, errors.New("expected load as the first frame")
	}
	work, err := loadWork(apps, load)
	if err != nil {
		return c.loadFailed(err)
	}
	if load.Http != nil {
		if listenErr != nil {
			return c.loadFailed(listenErr)
		}
		return work.stopped(serveHTTP(c, work, load.Http.Kind, listener))
	}
	if work.call == nil {
		return c.loadFailed(fmt.Errorf("%s serves HTTP and runs no tasks", load.Handler))
	}
	if err := c.send(runnerproto.Loaded{Type: runnerproto.LoadedTypeLoaded}, nil); err != nil {
		return 0, err
	}
	return work.stopped(serveAttempts(c, work, valueOr(load.Concurrency, 1)))
}

type loadedWork struct {
	runnable
	startup StartupContext
	around  map[string][]namedHook[AttemptHook]
	ending  []namedHook[StopHook]
}

type namedHook[H any] struct {
	name string
	run  H
}

func loadWork(apps []*App, load *runnerproto.Load) (loadedWork, error) {
	found, err := findRunnable(apps, load.Handler)
	if err != nil {
		return loadedWork{}, err
	}
	work := loadedWork{runnable: found, around: map[string][]namedHook[AttemptHook]{}, startup: StartupContext{
		Workspace:         os.Getenv("LAZYCLOUD_WORKSPACE"),
		ContainerID:       os.Getenv("CONTAINER_ID"),
		ContainerHostname: os.Getenv("HOSTNAME"),
		Handler:           load.Handler,
	}}
	named := valueOr(load.Hooks, runnerproto.LifecycleHooks{})
	for _, event := range []struct {
		name  string
		named *runnerproto.HookReferences
		hooks []AttemptHook
	}{
		{onRunning, named.OnRunning, found.hooks.OnRunning},
		{onSuccess, named.OnSuccess, found.hooks.OnSuccess},
		{onError, named.OnError, found.hooks.OnError},
		{onRetry, named.OnRetry, found.hooks.OnRetry},
		{onFailure, named.OnFailure, found.hooks.OnFailure},
		{onFinish, named.OnFinish, found.hooks.OnFinish},
	} {
		hooks, err := findHooks(load.Handler, event.name, event.named, event.hooks)
		if err != nil {
			return loadedWork{}, err
		}
		work.around[event.name] = hooks
	}
	starting, err := findHooks(load.Handler, onStart, named.OnStart, found.onStart)
	if err != nil {
		return loadedWork{}, err
	}
	if work.ending, err = findHooks(load.Handler, onStop, named.OnStop, found.onStop); err != nil {
		return loadedWork{}, err
	}
	for _, hook := range starting {
		if _, err := recovered(func() (None, error) { return None{}, hook.run(context.Background(), work.startup) }); err != nil {
			return loadedWork{}, err
		}
	}
	return work, nil
}

func findHooks[H any](handler, event string, named *runnerproto.HookReferences, registered []H) ([]namedHook[H], error) {
	var found []namedHook[H]
	for _, name := range valueOr(named, nil) {
		i := 0
		for i < len(registered) && hookName(handler, event, i) != name {
			i++
		}
		if i == len(registered) {
			return nil, fmt.Errorf("this program registers no hook %s", name)
		}
		found = append(found, namedHook[H]{name: name, run: registered[i]})
	}
	return found, nil
}

func (w loadedWork) stopped(code int, err error) (int, error) {
	if code != 0 || err != nil {
		return code, err
	}
	for _, hook := range w.ending {
		reportHook(os.Stderr, hook.name, func() error { return hook.run(context.Background(), w.startup) })
	}
	return 0, nil
}

func serveAttempts(c *connection, work loadedWork, concurrency int) (int, error) {
	terminated, ignore := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer ignore()
	// The supervisor kills what remains of the process two seconds after the
	// signal, so nothing more is read once it came.
	defer context.AfterFunc(terminated, func() { _ = c.socket.SetReadDeadline(time.Unix(1, 0)) })()
	var running sync.WaitGroup
	slots := make(chan struct{}, concurrency)
	for {
		message, payload, err := runnerproto.Read(c.socket)
		if terminated.Err() != nil {
			running.Wait()
			return terminatedExit, nil
		}
		if errors.Is(err, io.EOF) {
			running.Wait()
			return 0, nil
		}
		if err != nil {
			return 0, err //nolint:wrapcheck // Names its step.
		}
		invoke, ok := message.(*runnerproto.Invoke)
		if !ok {
			return 0, errors.New("load after the handler loaded")
		}
		if concurrency == 1 {
			if reply, result := work.run(terminated, invoke, payload, nil); reply != nil {
				if err := c.send(reply, result); err != nil {
					return 0, err
				}
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			return 0, fmt.Errorf("more than %d attempts at once", concurrency)
		}
		running.Go(func() {
			output := c.routedOutput(runnerproto.Output{Type: runnerproto.OutputTypeOutput, AttemptId: invoke.AttemptId})
			reply, result := work.run(terminated, invoke, payload, output)
			output.close()
			// The supervisor may send the next attempt as soon as it reads the reply.
			<-slots
			if reply == nil {
				return
			}
			if err := c.send(reply, result); err != nil {
				fmt.Fprintln(os.Stderr, "lazycloud runner:", err)
				_ = c.socket.Close()
			}
		})
	}
}

// run answers nil when the platform ended the attempt: it recorded why.
func (w loadedWork) run(terminated context.Context, invoke *runnerproto.Invoke, payload []byte, output *routedOutput) (any, []byte) {
	root := cmp.Or(valueOr(invoke.RootTaskId, ""), invoke.TaskId)
	ctx, cancel := context.WithCancel(withAttempt(terminated, invoke.TaskId, root, output))
	defer cancel()
	limited := ctx
	if invoke.Deadline != nil {
		var expire context.CancelFunc
		limited, expire = context.WithDeadline(ctx, *invoke.Deadline)
		defer expire()
	}
	about := AttemptContext{
		StartupContext: w.startup,
		TaskID:         invoke.TaskId,
		RootTaskID:     root,
		ParentTaskID:   valueOr(invoke.ParentTaskId, ""),
		Attempt:        valueOr(invoke.AttemptNumber, 1),
		MaxAttempts:    valueOr(invoke.MaxAttempts, 1),
	}
	started := time.Now()
	w.runHooks(limited, onRunning, about)
	result, err := recovered(func() ([]byte, error) {
		arguments, err := readArguments(payload)
		if err != nil {
			return nil, err
		}
		result, err := w.call(limited, arguments)
		if err != nil {
			return nil, err
		}
		return encodeResult(limited, result)
	})
	about.Duration, about.Err = time.Since(started), err
	if err == nil {
		w.runHooks(ctx, onSuccess, about)
		w.runHooks(ctx, onFinish, about)
		return runnerproto.Succeeded{Type: runnerproto.SucceededTypeSucceeded, AttemptId: invoke.AttemptId}, result
	}
	if limited.Err() != nil {
		return nil, nil
	}
	invalid, refused := refusalOf(err)
	final := refused && !invalid.passing
	about.Retrying = valueOr(invoke.RetryOnError, false) && !final
	w.runHooks(ctx, onError, about)
	if about.Retrying {
		w.runHooks(ctx, onRetry, about)
	} else {
		w.runHooks(ctx, onFailure, about)
	}
	w.runHooks(ctx, onFinish, about)
	return runnerproto.Failed{Type: runnerproto.FailedTypeFailed, AttemptId: invoke.AttemptId, Error: runnerError(err), Final: new(final)}, nil
}

func (w loadedWork) runHooks(ctx context.Context, event string, about AttemptContext) {
	for _, hook := range w.around[event] {
		reportHook(ErrorOutput(ctx), hook.name, func() error { return hook.run(ctx, about) })
	}
}

func reportHook(to io.Writer, name string, run func() error) {
	if _, err := recovered(func() (None, error) { return None{}, run() }); err != nil {
		_, _ = fmt.Fprintf(to, "lifecycle hook failed: %s: %s\n", name, reportOf(err).summary())
	}
}

func encodeResult(ctx context.Context, result any) ([]byte, error) {
	if _, none := result.(None); none {
		return []byte("null"), nil
	}
	encoded, err := json.Marshal(result, json.WithMarshalers(json.JoinMarshalers(savingFiles(ctx), refusingBytes(errBytes))))
	if err != nil {
		return nil, fmt.Errorf("a %T return value cannot be sent as JSON: %w", result, err)
	}
	if len(encoded) > runnerproto.MaxPayloadBytes {
		return nil, fmt.Errorf("encoded return value is %d bytes; the limit is %d", len(encoded), runnerproto.MaxPayloadBytes)
	}
	return encoded, nil
}

type panicError struct {
	value any
	stack string
}

func (p *panicError) Error() string { return fmt.Sprint(p.value) }

func (p *panicError) Unwrap() error {
	err, _ := p.value.(error)
	return err
}

func recovered[T any](run func() (T, error)) (result T, err error) {
	ended := make(chan struct{})
	// runtime.Goexit, which a test helper calls, ends only this goroutine.
	go func() {
		defer close(ended)
		returned := false
		defer func() {
			if value := recover(); value != nil {
				err = &panicError{value: value, stack: userStack()}
			} else if !returned {
				err = errors.New("the handler ended its goroutine with runtime.Goexit instead of returning")
			}
		}()
		result, err = run()
		returned = true
	}()
	<-ended
	return result, err
}

func userStack() string {
	var stack strings.Builder
	for frame := range userFrames() {
		_, _ = fmt.Fprintf(&stack, "\n%s\n\t%s:%d", frame.Function, frame.File, frame.Line)
	}
	return stack.String()
}

func userFrames() iter.Seq[runtime.Frame] {
	callers := make([]uintptr, 128)
	frames := runtime.CallersFrames(callers[:runtime.Callers(1, callers)])
	sdk := reflect.TypeFor[App]().PkgPath() + "."
	return func(yield func(runtime.Frame) bool) {
		for more := true; more; {
			var frame runtime.Frame
			frame, more = frames.Next()
			if frame.PC == 0 || strings.HasPrefix(frame.Function, "runtime.") || strings.HasPrefix(frame.Function, sdk) {
				continue
			}
			if !yield(frame) {
				return
			}
		}
	}
}

type failureReport struct{ kind, message, stack string }

func reportOf(err error) failureReport {
	// fmt survives an Error method that panics, such as one on a nil pointer.
	report := failureReport{kind: "error", message: fmt.Sprint(err)}
	_, _ = recovered(func() (None, error) {
		report.kind = cmp.Or(errorType(err), "error")
		if panicked, ok := errors.AsType[*panicError](err); ok {
			report.stack = panicked.stack
		}
		return None{}, nil
	})
	return report
}

func (r failureReport) summary() string { return r.kind + ": " + r.message }

func (r failureReport) traceback() string {
	if r.stack == "" {
		return r.summary() + "\n"
	}
	return r.summary() + "\n" + r.stack + "\n"
}

func errorType(err error) string {
	if panicked, ok := err.(*panicError); ok { //nolint:errorlint // Only the panic itself, not an error that wraps one.
		return cmp.Or(errorType(panicked.Unwrap()), "panic")
	}
	if err == nil {
		return ""
	}
	if _, refused := refusalOf(err); refused {
		return "InvalidInputError"
	}
	name := strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
	if !strings.HasPrefix(name, "fmt.") && !strings.HasPrefix(name, "errors.") && !strings.HasPrefix(name, "runtime.") {
		return name
	}
	if several, ok := err.(interface{ Unwrap() []error }); ok {
		if all := several.Unwrap(); len(all) > 0 {
			return errorType(all[0])
		}
	}
	return errorType(errors.Unwrap(err))
}

func runnerError(err error) runnerproto.RunnerError {
	report := reportOf(err)
	return runnerproto.RunnerError{Type: report.kind, Message: sendable(report.message), Traceback: new(sendable(report.traceback()))}
}

// sendable is text a frame's header can carry: UTF-8, and short enough that
// JSON's escapes keep the header under its limit.
func sendable(text string) string {
	return strings.ToValidUTF8(text[:min(len(text), maxErrorTextBytes)], "\uFFFD")
}

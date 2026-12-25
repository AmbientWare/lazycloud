package lazycloud

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
	"github.com/AmbientWare/lazycloud-go/internal/runnerproto"
)

// The descriptors and exit codes of contracts/runner.yaml.
const (
	runnerEnv = "LAZYCLOUD_RUNNER_FD"
	httpEnv   = "LAZYCLOUD_HTTP_FD"

	loadFailedExit    = 1
	protocolErrorExit = 2
)

const (
	onStart   = "on_start"
	onRunning = "on_running"
	onSuccess = "on_success"
	onError   = "on_error"
	onRetry   = "on_retry"
	onFailure = "on_failure"
	onFinish  = "on_finish"
)

func handlerName(app string, kind api.WorkloadKind, name string) string {
	return fmt.Sprintf("%s.%s.%s", app, kind, name)
}

func hookName(handler, event string, position int) string {
	return fmt.Sprintf("%s.%s.%d", handler, event, position)
}

// runnable is a workload the runner loads. Functions and endpoints are called
// with arguments; web apps and realtime handlers serve requests themselves.
type runnable struct {
	call    handlerCall
	serve   http.Handler
	onStart []StartHook
	hooks   Hooks
}

func (f *Function[In, Out]) runnable() runnable {
	return runnable{call: callOf(f.handler), onStart: f.options.OnStart, hooks: f.options.Hooks}
}

func (e *Endpoint[In, Out]) runnable() runnable {
	return runnable{call: callOf(e.handler), onStart: e.options.OnStart}
}

func (w *Web) runnable() runnable {
	return runnable{serve: w.handler, onStart: w.options.OnStart}
}

func (r *Realtime[In, Out]) runnable() runnable {
	return runnable{serve: realtimeHandler(r.handler), onStart: r.options.OnStart}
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

// connection is the frame socket to the supervisor. Replies and output are
// written from every attempt's goroutine.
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

// serve answers the supervisor until it closes the socket and returns the exit
// code. An error is a broken protocol.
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
		return serveHTTP(c, work, load.Http.Kind, listener)
	}
	if work.call == nil {
		return c.loadFailed(fmt.Errorf("%s serves HTTP and runs no tasks", load.Handler))
	}
	if err := c.send(runnerproto.Loaded{Type: runnerproto.LoadedTypeLoaded}, nil); err != nil {
		return 0, err
	}
	return 0, serveAttempts(c, work, valueOr(load.Concurrency, 1))
}

// loadedWork is a handler that is ready for work, with the hooks to run around
// each attempt by event.
type loadedWork struct {
	runnable
	startup StartupContext
	around  map[string][]namedHook[AttemptHook]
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

// serveAttempts runs invocations until the supervisor closes the socket. With
// a concurrency above 1 each has a goroutine, which ends with the process: the
// supervisor closes the socket only to stop all of them.
func serveAttempts(c *connection, work loadedWork, concurrency int) error {
	running := make(chan struct{}, concurrency)
	for {
		message, payload, err := runnerproto.Read(c.socket)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err //nolint:wrapcheck // Names its step.
		}
		invoke, ok := message.(*runnerproto.Invoke)
		if !ok {
			return errors.New("load after the handler loaded")
		}
		if concurrency == 1 {
			if err := c.send(work.run(invoke, payload, nil)); err != nil {
				return err
			}
			continue
		}
		select {
		case running <- struct{}{}:
		default:
			return fmt.Errorf("more than %d attempts at once", concurrency)
		}
		go func() {
			defer func() { <-running }()
			output := c.routedOutput(runnerproto.Output{Type: runnerproto.OutputTypeOutput, AttemptId: invoke.AttemptId})
			reply, result := work.run(invoke, payload, output)
			output.close()
			if err := c.send(reply, result); err != nil {
				fmt.Fprintln(os.Stderr, "lazycloud runner:", err)
			}
		}()
	}
}

// run is one attempt. A nil output is this process's own.
func (w loadedWork) run(invoke *runnerproto.Invoke, payload []byte, output *routedOutput) (any, []byte) {
	root := cmp.Or(valueOr(invoke.RootTaskId, ""), invoke.TaskId)
	ctx, cancel := context.WithCancel(withAttempt(context.Background(), invoke.TaskId, root, output))
	defer cancel()
	about := AttemptContext{
		StartupContext: w.startup,
		TaskID:         invoke.TaskId,
		RootTaskID:     root,
		ParentTaskID:   valueOr(invoke.ParentTaskId, ""),
		Attempt:        valueOr(invoke.AttemptNumber, 1),
		MaxAttempts:    valueOr(invoke.MaxAttempts, 1),
	}
	started := time.Now()
	w.runHooks(ctx, onRunning, about)
	result, err := recovered(func() ([]byte, error) {
		arguments, err := readArguments(payload)
		if err != nil {
			return nil, err
		}
		result, err := w.call(ctx, arguments)
		if err != nil {
			return nil, err
		}
		return encodeResult(result)
	})
	about.Duration, about.Err = time.Since(started), err
	if err == nil {
		w.runHooks(ctx, onSuccess, about)
		w.runHooks(ctx, onFinish, about)
		return runnerproto.Succeeded{Type: runnerproto.SucceededTypeSucceeded, AttemptId: invoke.AttemptId}, result
	}
	w.runHooks(ctx, onError, about)
	about.Retrying = about.Attempt < about.MaxAttempts
	if about.Retrying {
		w.runHooks(ctx, onRetry, about)
	} else {
		w.runHooks(ctx, onFailure, about)
	}
	w.runHooks(ctx, onFinish, about)
	return runnerproto.Failed{Type: runnerproto.FailedTypeFailed, AttemptId: invoke.AttemptId, Error: runnerError(err)}, nil
}

func (w loadedWork) runHooks(ctx context.Context, event string, about AttemptContext) {
	for _, hook := range w.around[event] {
		if _, err := recovered(func() (None, error) { return None{}, hook.run(ctx, about) }); err != nil {
			_, _ = fmt.Fprintf(ErrorOutput(ctx), "lifecycle hook failed: %s: %s: %v\n", hook.name, errorType(err), err)
		}
	}
}

func encodeResult(result any) ([]byte, error) {
	if _, none := result.(None); none {
		return []byte("null"), nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("a %T return value cannot be sent as JSON: %w", result, err)
	}
	if len(encoded) > runnerproto.MaxPayloadBytes {
		return nil, fmt.Errorf("encoded return value is %d bytes; the limit is %d", len(encoded), runnerproto.MaxPayloadBytes)
	}
	return encoded, nil
}

// panicError is a panic in a handler or hook, which fails its work and not the
// process.
type panicError struct {
	value any
	stack []byte
}

func (p *panicError) Error() string { return fmt.Sprint(p.value) }

func (p *panicError) Unwrap() error {
	err, _ := p.value.(error)
	return err
}

func recovered[T any](run func() (T, error)) (result T, err error) {
	defer func() {
		if value := recover(); value != nil {
			err = &panicError{value: value, stack: debug.Stack()}
		}
	}()
	return run()
}

// errorType names err for the caller. The standard library's own wrappers and
// plain errors say nothing, so a wrapper counts as what it wraps.
func errorType(err error) string {
	if panicked, ok := err.(*panicError); ok { //nolint:errorlint // Only the panic itself, not an error that wraps one.
		if err = panicked.Unwrap(); err == nil {
			return "panic"
		}
	}
	name := strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
	if !strings.HasPrefix(name, "fmt.") && !strings.HasPrefix(name, "errors.") {
		return name
	}
	wrapped := errors.Unwrap(err)
	if several, ok := err.(interface{ Unwrap() []error }); ok { //nolint:errorlint // Only err's own list, not one it wraps.
		if all := several.Unwrap(); len(all) > 0 {
			wrapped = all[0]
		}
	}
	if wrapped == nil {
		return "error"
	}
	return errorType(wrapped)
}

func runnerError(err error) runnerproto.RunnerError {
	// fmt survives an Error method that panics, such as one on a nil pointer.
	message := fmt.Sprint(err)
	return runnerproto.RunnerError{Type: errorType(err), Message: message, Traceback: new(traceback(err))}
}

// traceback is err as it is shown: its type, message and, for a panic, stack.
func traceback(err error) string {
	text := fmt.Sprintf("%s: %v\n", errorType(err), err)
	if panicked, ok := errors.AsType[*panicError](err); ok {
		text += "\n" + string(panicked.stack)
	}
	return text
}

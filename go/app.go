package lazycloud

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
)

// None is the input of a handler that takes nothing and the output of one
// that returns nothing.
type None struct{}

// App owns the workloads deployed under one name.
type App struct {
	// File is a file of the Go main package that defines the app, as
	// `lazycloud deploy` takes it, such as "cmd/billing/main.go". Main sets it
	// from its caller; set it to call functions or deploy from a test or from
	// another program.
	File string

	name      string
	workloads []workload
	problems  []error
	defined   place
	places    map[workload]place
	prepared  preparedReleases
}

// NewApp names an app. The name is its stable identity in the workspace: a
// short lowercase slug such as "billing" or "reporting_api".
func NewApp(name string) *App {
	return &App{name: name, defined: definedAt()}
}

// Name returns the app's name.
func (a *App) Name() string { return a.name }

type workload interface {
	identity() (WorkloadKind, string)
	define(*definition)
}

func (a *App) register(w workload) {
	kind, name := w.identity()
	if slices.ContainsFunc(a.workloads, func(other workload) bool {
		k, n := other.identity()
		return k == kind && n == name
	}) {
		a.problems = append(a.problems, definedAt().problem(fmt.Errorf("app %s defines the %s %q twice", a.name, kind, name)))
		return
	}
	if a.places == nil {
		a.places = map[workload]place{}
	}
	a.places[w] = definedAt()
	a.workloads = append(a.workloads, w)
}

type place struct {
	file string
	line int
}

func definedAt() place {
	for frame := range userFrames() {
		return place{file: frame.File, line: frame.Line}
	}
	return place{}
}

func (p place) String() string {
	if p.line == 0 {
		return ""
	}
	file := p.file
	if directory, wdErr := os.Getwd(); wdErr == nil {
		if relative, relErr := filepath.Rel(directory, file); relErr == nil && filepath.IsLocal(relative) {
			file = relative
		}
	}
	// The CLI builds with -trimpath, which names a file by its module's path.
	if build, ok := debug.ReadBuildInfo(); ok {
		file = strings.TrimPrefix(file, build.Main.Path+"/")
	}
	return fmt.Sprintf("%s:%d", file, p.line)
}

func (p place) problem(err error) error {
	if p.line == 0 {
		return err
	}
	return fmt.Errorf("%s: %w", p, err)
}

// Function is a handler that runs remotely, called through its methods.
type Function[In, Out any] struct {
	Previewable

	handler func(context.Context, In) (Out, error)
	options FunctionOptions
}

// Function registers a handler that runs remotely when called, on a schedule
// or both. In is a struct whose fields are the call's parameters: a field's
// JSON name is the keyword other languages use, its order the position. A
// field must be given unless it is a pointer, is tagged omitempty or omitzero,
// or has a default in a tag: text as it is, such as `default:"small"`, and
// anything else as JSON, such as `default:"10"`. The tag
// `schema:"enum=small|large"` limits text or a number to the values listed,
// and `schema:"format=uuid"` names its JSON Schema format.
//
// A default is for calls that leave the field out. A zero value sent from Go
// is a value like any other; tag the field omitzero, or call with SpawnArgs,
// to leave it out.
//
// A handler that calls its own function registers it in init, because Go
// refuses a variable whose initial value refers to itself.
func (a *App) Function[In, Out any](name string, handler func(context.Context, In) (Out, error), options FunctionOptions) *Function[In, Out] {
	f := &Function[In, Out]{app: a, kind: KindFunction, name: name, handler: handler, options: options}
	a.register(f)
	return f
}

// Endpoint is a typed handler that answers HTTP requests.
type Endpoint[In, Out any] struct {
	Previewable

	handler func(context.Context, In) (Out, error)
	options EndpointOptions
}

// Reply is an endpoint's result with its own status and headers.
type Reply[T any] struct {
	Body T
	// StatusCode is 200 when zero.
	StatusCode int
	Headers    http.Header
}

type replier interface {
	reply() (int, http.Header, any)
}

func (r Reply[T]) reply() (int, http.Header, any) { return r.StatusCode, r.Headers, r.Body }

// Endpoint registers a handler that answers HTTP requests. The JSON body and
// the query become In, and Out becomes the response: text and bytes as they
// are, a Reply with its status and headers, anything else as JSON.
func (a *App) Endpoint[In, Out any](name string, handler func(context.Context, In) (Out, error), options EndpointOptions) *Endpoint[In, Out] {
	e := &Endpoint[In, Out]{app: a, kind: KindEndpoint, name: name, handler: handler, options: options}
	a.register(e)
	return e
}

// Web is an HTTP application.
type Web struct {
	Previewable

	handler http.Handler
	options WebOptions
}

// Web registers an http.Handler, such as a ServeMux or any Go web framework's
// router. WebSocket upgrades reach it too, and their contexts end when the
// container stops. A request's RemoteAddr is the caller's address.
func (a *App) Web(name string, handler http.Handler, options WebOptions) *Web {
	w := &Web{app: a, kind: KindWeb, name: name, handler: handler, options: options}
	a.register(w)
	return w
}

// Realtime is a handler called once per WebSocket message.
type Realtime[In, Out any] struct {
	Previewable

	handler func(context.Context, In) (Out, error)
	options WebOptions
}

// Realtime registers a handler called once per WebSocket message, whose
// results are sent back. In is a string or bytes to receive the message as it
// is, or any type to read it as JSON. Out is sent the same way, and a None or
// nil one sends nothing. An Out that is a channel, an iter.Seq or an
// iter.Seq2 of values and errors sends each of its values.
func (a *App) Realtime[In, Out any](name string, handler func(context.Context, In) (Out, error), options WebOptions) *Realtime[In, Out] {
	r := &Realtime[In, Out]{app: a, kind: KindWeb, name: name, handler: handler, options: options}
	a.register(r)
	return r
}

// Pod is a long-running container that runs its own command.
type Pod struct {
	Deployable

	options PodOptions
	devbox  *DevboxOptions
}

// Pod registers a container that runs its own command, such as a server or a
// worker.
func (a *App) Pod(name string, options PodOptions) *Pod {
	p := &Pod{app: a, kind: KindPod, name: name, options: options}
	a.register(p)
	return p
}

// Devbox registers a devbox: a pod reached over SSH whose root
// filesystem is a disk, so everything written outside a volume survives a stop
// or a move to another host.
func (a *App) Devbox(name string, options DevboxOptions) *Pod {
	p := &Pod{app: a, kind: KindPod, name: name, devbox: &options}
	a.register(p)
	return p
}

// Sandbox defines on-demand containers for running commands, code and Docker,
// started with Create. Deploying the app does not start one.
type Sandbox struct {
	app     *App
	name    string
	options SandboxOptions
}

func (s *Sandbox) identity() (WorkloadKind, string) { return KindSandbox, s.name }

// Sandbox registers a sandbox definition.
func (a *App) Sandbox(name string, options SandboxOptions) *Sandbox {
	s := &Sandbox{app: a, name: name, options: options}
	a.register(s)
	return s
}

package lazycloud

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// None is the input of a handler that takes nothing and the output of one
// that returns nothing.
type None struct{}

// App owns the workloads deployed under one name.
type App struct {
	// Package is the Go main package that defines the app, as a path or an
	// import path. Main sets it from its caller; set it to call functions from
	// a test or from another program.
	Package string

	name      string
	workloads []workload
	problems  []error
	prepared  preparedReleases
}

// NewApp names an app. The name is its stable identity in the workspace: a
// short lowercase slug such as "billing" or "reporting_api".
func NewApp(name string) *App { return &App{name: name} }

// Name returns the app's name.
func (a *App) Name() string { return a.name }

type workload interface {
	identity() (api.WorkloadKind, string)
	define(*definition)
}

func (a *App) register(w workload) {
	kind, name := w.identity()
	if slices.ContainsFunc(a.workloads, func(other workload) bool {
		k, n := other.identity()
		return k == kind && n == name
	}) {
		a.problems = append(a.problems, fmt.Errorf("app %s defines the %s %q twice", a.name, kind, name))
		return
	}
	a.workloads = append(a.workloads, w)
}

func option[O any](a *App, name string, given []O) O {
	if len(given) > 1 {
		a.problems = append(a.problems, fmt.Errorf("%s in app %s has %d option values; it takes one", name, a.name, len(given)))
	}
	if len(given) == 0 {
		var none O
		return none
	}
	return given[0]
}

// Function is a handler that runs remotely, called through its methods.
type Function[In, Out any] struct {
	app     *App
	name    string
	handler func(context.Context, In) (Out, error)
	options FunctionOptions
}

func (f *Function[In, Out]) identity() (api.WorkloadKind, string) {
	return api.WorkloadKindFunction, f.name
}

// Function registers a handler that runs remotely when called, on a schedule
// or both. In is a struct whose fields are the call's parameters: a field's
// JSON name is the keyword other languages use, its order the position. A
// field must be given unless it is a pointer, is tagged omitempty or omitzero,
// or has its default as JSON in a tag, such as `default:"10"`. The tag
// `schema:"enum=small|large"` limits text or a number to the values listed,
// and `schema:"format=uuid"` names its JSON Schema format.
//
// A handler that calls its own function registers it in init, because Go
// refuses a variable whose initial value refers to itself.
func (a *App) Function[In, Out any](name string, handler func(context.Context, In) (Out, error), options ...FunctionOptions) *Function[In, Out] {
	f := &Function[In, Out]{app: a, name: name, handler: handler, options: option(a, name, options)}
	a.register(f)
	return f
}

// Endpoint is a typed handler that answers HTTP requests.
type Endpoint[In, Out any] struct {
	app     *App
	name    string
	handler func(context.Context, In) (Out, error)
	options EndpointOptions
}

func (e *Endpoint[In, Out]) identity() (api.WorkloadKind, string) {
	return api.WorkloadKindEndpoint, e.name
}

// Reply is an endpoint's result with its own status and headers. Without a
// Status it is 200.
type Reply[T any] struct {
	Status int
	Header http.Header
	Body   T
}

type replier interface {
	reply() (int, http.Header, any)
}

func (r Reply[T]) reply() (int, http.Header, any) { return r.Status, r.Header, r.Body }

// Endpoint registers a handler that answers HTTP requests. The JSON body and
// the query become In, and Out becomes the response: text and bytes as they
// are, a Reply with its status and headers, anything else as JSON.
func (a *App) Endpoint[In, Out any](name string, handler func(context.Context, In) (Out, error), options ...EndpointOptions) *Endpoint[In, Out] {
	e := &Endpoint[In, Out]{app: a, name: name, handler: handler, options: option(a, name, options)}
	a.register(e)
	return e
}

// Web is an HTTP application.
type Web struct {
	app     *App
	name    string
	handler http.Handler
	options WebOptions
}

func (w *Web) identity() (api.WorkloadKind, string) { return api.WorkloadKindWeb, w.name }

// Web registers an http.Handler, such as a ServeMux or any Go web framework's
// router. WebSocket upgrades reach it too. A request's RemoteAddr is the
// caller's address.
func (a *App) Web(name string, handler http.Handler, options ...WebOptions) *Web {
	w := &Web{app: a, name: name, handler: handler, options: option(a, name, options)}
	a.register(w)
	return w
}

// Realtime is a handler called once per WebSocket message.
type Realtime[In, Out any] struct {
	app     *App
	name    string
	handler func(context.Context, In) (Out, error)
	options WebOptions
}

func (r *Realtime[In, Out]) identity() (api.WorkloadKind, string) {
	return api.WorkloadKindWeb, r.name
}

// Realtime registers a handler called once per WebSocket message, whose
// results are sent back. In is a string or bytes to receive the message as it
// is, or any type to read it as JSON. Out is sent the same way, and a None or
// nil one sends nothing. An Out that is a channel, an iter.Seq or an
// iter.Seq2 of values and errors sends each of its values.
func (a *App) Realtime[In, Out any](name string, handler func(context.Context, In) (Out, error), options ...WebOptions) *Realtime[In, Out] {
	r := &Realtime[In, Out]{app: a, name: name, handler: handler, options: option(a, name, options)}
	a.register(r)
	return r
}

// Pod is a long-running container that runs its own command.
type Pod struct {
	app     *App
	name    string
	options PodOptions
	devbox  *DevboxOptions
}

func (p *Pod) identity() (api.WorkloadKind, string) { return api.WorkloadKindPod, p.name }

// Pod registers a container that runs its own command, such as a server or a
// worker.
func (a *App) Pod(name string, options PodOptions) *Pod {
	p := &Pod{app: a, name: name, options: options}
	a.register(p)
	return p
}

// Devbox registers a development machine: a pod reached over SSH whose root
// filesystem is a disk, so everything written outside a volume survives a stop
// or a move to another host.
func (a *App) Devbox(name string, options DevboxOptions) *Pod {
	p := &Pod{app: a, name: name, devbox: &options}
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

func (s *Sandbox) identity() (api.WorkloadKind, string) { return api.WorkloadKindSandbox, s.name }

// Sandbox registers a sandbox definition.
func (a *App) Sandbox(name string, options ...SandboxOptions) *Sandbox {
	s := &Sandbox{app: a, name: name, options: option(a, name, options)}
	a.register(s)
	return s
}

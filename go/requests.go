package lazycloud

import (
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	defaultRequestTime = 3 * time.Minute
	requestMargin      = 30 * time.Second
)

// Via is which running copy of a workload answers a request.
type Via string

const (
	// ViaAny takes a preview running on this machine, or else the deployment.
	ViaAny      Via = ""
	ViaPreview  Via = "preview"
	ViaDeployed Via = "deployed"
)

// Target chooses what answers a request. The zero value is ViaAny.
type Target struct {
	Via Via
	// Name is the deployed workload's name when it is not the definition's.
	Name string
	// Version is a deployed version other than the active one.
	Version int
}

// Response is what a workload answered.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	URL        string
}

// JSON reads the body into a value.
func (r *Response) JSON(into any) error {
	if err := jsonv2.Unmarshal(r.Body, into); err != nil {
		return fmt.Errorf("read the answer of %s as JSON: %w", r.URL, err)
	}
	return nil
}

// WebRequest is a request to a web app. Body is sent as it is, JSON encoded.
type WebRequest struct {
	// Method is POST when empty.
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
	JSON   any
}

// Local runs the handler in this process.
func (e *Endpoint[In, Out]) Local(ctx context.Context, in In) (Out, error) { return e.handler(ctx, in) }

// Request calls the endpoint over HTTP: a preview running on this machine, or
// the deployment, unless target says otherwise.
func (e *Endpoint[In, Out]) Request(ctx context.Context, in In, target ...Target) (*Response, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	input, err := c.input(in)
	if err != nil {
		return nil, err
	}
	method := http.MethodPost
	if methods := e.options.Methods; len(methods) > 0 && !slices.ContainsFunc(methods, func(m string) bool { return strings.EqualFold(m, method) }) {
		method = strings.ToUpper(methods[0])
	}
	return httpWorkload{
		app: e.app.name, name: e.name, kind: api.WorkloadKindEndpoint, preview: api.PreviewKindEndpoint, options: e.options.HTTPOptions,
	}.request(ctx, c, WebRequest{Method: method, JSON: input.Value}, target)
}

// Request sends one request to the web app: a preview running on this
// machine, or the deployment, unless target says otherwise.
func (w *Web) Request(ctx context.Context, r WebRequest, target ...Target) (*Response, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	return httpWorkload{
		app: w.app.name, name: w.name, kind: api.WorkloadKindWeb, preview: api.PreviewKindWeb, options: w.options.HTTPOptions,
	}.request(ctx, c, r, target)
}

type httpWorkload struct {
	app, name string
	kind      api.WorkloadKind
	preview   api.PreviewKind
	options   HTTPOptions
}

// address is where the workload answers and whether it asks for a token. One
// that does not is given none.
func (w httpWorkload) address(ctx context.Context, c platform, target Target) (string, bool, error) {
	if target.Via != ViaDeployed && target.Version == 0 && IsLocal() {
		running, err := c.runningPreview(ctx, w.app, w.preview, w.name)
		if err != nil {
			return "", false, err
		}
		if running != nil {
			return running.URL, w.options.Authorized == nil || *w.options.Authorized, nil
		}
	}
	if target.Via == ViaPreview {
		return "", false, fmt.Errorf("no preview of %s %s.%s is running; start one with `lazycloud serve`", w.kind, w.app, w.name)
	}
	name, version := cmp.Or(target.Name, w.name), ""
	if target.Version != 0 {
		version = strconv.Itoa(target.Version)
	}
	deployed, err := fetch[api.WorkloadDetail](ctx, c, apiRequest{
		method: http.MethodGet, path: []string{"apps", w.app, "workloads", string(w.kind), name}, query: query("version", version),
	})
	if hasCode(err, CodeNotFound) {
		return "", false, &DeploymentNotFoundError{Reference: w.app + "." + name}
	}
	if err != nil {
		return "", false, err
	}
	if deployed.Http == nil {
		return "", false, fmt.Errorf("%s %s.%s has no HTTP address", w.kind, w.app, name)
	}
	authorized := deployed.Release.Spec.Authorized
	address := deployed.Http.Url
	if target.Version != 0 {
		address = deployed.Http.VersionUrl
	}
	return address, authorized == nil || *authorized, nil
}

func (w httpWorkload) request(ctx context.Context, c platform, r WebRequest, targets []Target) (*Response, error) {
	var target Target
	if len(targets) > 1 {
		return nil, errors.New("a request takes one Target")
	}
	if len(targets) == 1 {
		target = targets[0]
	}
	if r.Body != nil && r.JSON != nil {
		return nil, errors.New("a WebRequest has a Body or JSON, not both")
	}
	address, authorized, err := w.address(ctx, c, target)
	if err != nil {
		return nil, err
	}
	if r.Path != "" {
		address = strings.TrimRight(address, "/") + "/" + strings.TrimLeft(r.Path, "/")
	}
	if len(r.Query) > 0 {
		separator := "?"
		if strings.Contains(address, "?") {
			separator = "&"
		}
		address += separator + r.Query.Encode()
	}
	out := outgoing{
		client: http.Client{CheckRedirect: noRedirect}, method: cmp.Or(strings.ToUpper(r.Method), http.MethodPost), url: address,
		header: r.Header.Clone(), wait: cmp.Or(w.options.Timeout, defaultRequestTime) + requestMargin,
	}
	if out.header == nil {
		out.header = http.Header{}
	}
	if authorized && c.token != "" && out.header.Get("Authorization") == "" {
		out.header.Set("Authorization", "Bearer "+c.token)
	}
	out.content = bytesContent(r.Body)
	if r.JSON != nil {
		body, err := jsonv2.Marshal(r.JSON)
		if err != nil {
			return nil, fmt.Errorf("encode the request: %w", err)
		}
		out.content = bytesContent(body)
		out.header.Set("Content-Type", "application/json")
	}
	answer, err := send(ctx, out)
	if err != nil {
		return nil, err
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := readBounded(answer.Body, maxBodyBytes)
	if err != nil {
		return nil, err
	}
	return &Response{StatusCode: answer.StatusCode, Header: answer.Header, Body: body, URL: address}, nil
}

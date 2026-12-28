package lazycloud

import (
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	defaultRequestTime = 2 * time.Minute
	requestMargin      = 30 * time.Second
)

// Via is which running copy of a workload answers a request.
type Via string

const (
	// ViaAny takes a preview running on this machine, or else the deployment.
	ViaAny      Via = "any"
	ViaPreview  Via = "preview"
	ViaDeployed Via = "deployed"
)

// Target chooses what answers a request. The zero value is ViaAny.
type Target struct {
	// Via is ViaAny when empty.
	Via Via
	// Name is the deployed workload's name when it is not the definition's, and
	// Version a deployed version other than the active one. Neither goes to a
	// preview.
	Name    string
	Version int
}

// Response is what a workload answered.
type Response struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	URL        string
}

// JSON reads the body into a value.
func (r *Response) JSON(into any) error {
	if err := jsonv2.Unmarshal(r.Body, into, resultValues()); err != nil {
		return fmt.Errorf("read the answer of %s as JSON: %w", r.URL, err)
	}
	return nil
}

func (r *Response) isJSON() bool {
	media, _, _ := strings.Cut(r.Headers.Get("Content-Type"), ";")
	media = strings.ToLower(strings.TrimSpace(media))
	return media == "application/json" || strings.HasSuffix(media, "+json")
}

// WebRequest is a request to a web app. Body is sent as it is, JSON encoded.
type WebRequest struct {
	// Method is POST when empty.
	Method  string
	Path    string
	Query   url.Values
	Headers http.Header
	Body    []byte
	JSON    any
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
	input, err := encodeArguments(in)
	if err != nil {
		return nil, err
	}
	method := http.MethodPost
	if methods := e.options.Methods; len(methods) > 0 && !slices.ContainsFunc(methods, func(m string) bool { return strings.EqualFold(m, method) }) {
		method = strings.ToUpper(methods[0])
	}
	return httpWorkload{
		app: e.app.name, name: e.name, kind: KindEndpoint, preview: api.PreviewKindEndpoint, options: e.options.HTTPOptions,
	}.request(ctx, c, WebRequest{Method: method, JSON: input}, target)
}

// Request sends one request to the web app: a preview running on this
// machine, or the deployment, unless target says otherwise.
func (w *Web) Request(ctx context.Context, r WebRequest, target ...Target) (*Response, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	return httpWorkload{
		app: w.app.name, name: w.name, kind: KindWeb, preview: api.PreviewKindWeb, options: w.options.HTTPOptions,
	}.request(ctx, c, r, target)
}

type httpWorkload struct {
	app, name string
	kind      WorkloadKind
	preview   api.PreviewKind
	options   HTTPOptions
}

func (w httpWorkload) address(ctx context.Context, c platform, target Target) (string, bool, error) {
	if target.Via != "" && target.Via != ViaAny && target.Via != ViaDeployed && target.Via != ViaPreview {
		return "", false, fmt.Errorf("a Target's Via is ViaDeployed or ViaPreview, not %q", target.Via)
	}
	deployment := target.Name != "" || target.Version != 0
	if deployment && target.Via == ViaPreview {
		return "", false, errors.New("a Target's Name and Version choose a deployment; leave them out with ViaPreview")
	}
	if target.Via != ViaDeployed && !deployment && IsLocal() {
		preview, running, err := c.runningPreview(ctx, w.app, w.preview, w.name)
		if err != nil {
			return "", false, err
		}
		if running {
			return preview.URL, w.options.Authorized == nil || *w.options.Authorized, nil
		}
	}
	if target.Via == ViaPreview {
		return "", false, &ConfigurationError{Message: fmt.Sprintf("no preview of %s %s.%s is running; start one with `lazycloud serve`", w.kind, w.app, w.name)}
	}
	name, version := cmp.Or(target.Name, w.name), ""
	reference := w.app + "." + name
	if target.Version != 0 {
		version = strconv.Itoa(target.Version)
		reference += "-v" + version
	}
	deployed, err := fetch[api.WorkloadDetail](ctx, c, apiRequest{
		method: http.MethodGet, path: []string{"apps", w.app, "workloads", string(w.kind), name}, query: query("version", version),
	})
	if hasCode(err, CodeNotFound) {
		return "", false, &WorkloadNotFoundError{Reference: reference}
	}
	if err != nil {
		return "", false, err
	}
	if deployed.HTTP == nil {
		return "", false, &FunctionOperationError{Message: fmt.Sprintf("%s %s.%s has no HTTP address", w.kind, w.app, name)}
	}
	authorized := deployed.Release.Spec.Authorized
	address := deployed.HTTP.URL
	if target.Version != 0 {
		address = deployed.HTTP.VersionURL
	}
	return address, authorized == nil || *authorized, nil
}

func (w httpWorkload) request(ctx context.Context, c platform, r WebRequest, targets []Target) (*Response, error) {
	if len(targets) > 1 {
		return nil, fmt.Errorf("a request to %s.%s has one Target, not %d", w.app, w.name, len(targets))
	}
	var target Target
	for _, target = range targets {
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
		header: r.Headers.Clone(), wait: cmp.Or(w.options.Timeout, defaultRequestTime) + requestMargin,
	}
	if out.header == nil {
		out.header = http.Header{}
	}
	if authorized && c.socket == "" && out.header.Get("Authorization") == "" {
		out.header.Set("Authorization", "Bearer "+c.token.Value())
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
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		return nil, err //nolint:wrapcheck // The body names the request it answers.
	}
	return &Response{StatusCode: answer.StatusCode, Headers: answer.Header, Body: body, URL: address}, nil
}

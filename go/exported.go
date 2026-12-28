package lazycloud

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"
)

// DeployedApp is an app deployed in a workspace, whatever language it is
// written in. Packages written by `lazycloud app export` call its workloads
// through the Deployed types, always in that workspace; without one it is the
// workspace the context selects.
type DeployedApp struct{ Workspace, Name string }

func (a DeployedApp) in(ctx context.Context) context.Context {
	if a.Workspace == "" {
		return ctx
	}
	return WithWorkspace(ctx, a.Workspace)
}

// DeployedFunction is a function of a DeployedApp. Its calls run the active
// release.
type DeployedFunction[In, Out any] struct {
	App  DeployedApp
	Name string
}

func (f DeployedFunction[In, Out]) function() *Function[In, Out] {
	return &Function[In, Out]{app: NewApp(f.App.Name), kind: KindFunction, name: f.Name}
}

// Remote is Function.Remote.
func (f DeployedFunction[In, Out]) Remote(ctx context.Context, in In) (Out, error) {
	return f.function().Remote(f.App.in(ctx), in)
}

// Spawn is Function.Spawn.
func (f DeployedFunction[In, Out]) Spawn(ctx context.Context, in In) (*Call[Out], error) {
	return f.function().Spawn(f.App.in(ctx), in)
}

// SpawnArgs is Function.SpawnArgs.
func (f DeployedFunction[In, Out]) SpawnArgs(ctx context.Context, args any) (*Call[Out], error) {
	return f.function().SpawnArgs(f.App.in(ctx), args)
}

// SpawnMap is Function.SpawnMap.
func (f DeployedFunction[In, Out]) SpawnMap(ctx context.Context, inputs []In) ([]*Call[Out], error) {
	return f.function().SpawnMap(f.App.in(ctx), inputs)
}

// Map is Function.Map.
func (f DeployedFunction[In, Out]) Map(ctx context.Context, inputs []In) iter.Seq2[Out, error] {
	return f.function().Map(f.App.in(ctx), inputs)
}

// DeployedEndpoint is an endpoint of a DeployedApp.
type DeployedEndpoint[In, Out any] struct {
	App  DeployedApp
	Name string
	// Methods it answers; POST among them when empty.
	Methods []string
	// Timeout is how long a call waits for the whole answer; two minutes when
	// zero.
	Timeout time.Duration
}

// Call calls the endpoint and reads its answer. An answer that is not a
// success is an APIError.
func (e DeployedEndpoint[In, Out]) Call(ctx context.Context, in In) (Out, error) {
	return readAnswer[Out](e.Request(ctx, in))
}

// Request calls the endpoint and returns its answer, whatever its status.
func (e DeployedEndpoint[In, Out]) Request(ctx context.Context, in In) (*Response, error) {
	endpoint := Endpoint[In, Out]{app: NewApp(e.App.Name), name: e.Name, options: EndpointOptions{
		Methods: e.Methods, HTTPOptions: HTTPOptions{Timeout: e.Timeout},
	}}
	ctx, end := answeredWithin(e.App.in(ctx), e.Timeout)
	defer end()
	return endpoint.Request(ctx, in, Target{Via: ViaDeployed})
}

func answeredWithin(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	limit := cmp.Or(timeout, defaultRequestTime)
	return context.WithTimeoutCause(ctx, limit, fmt.Errorf("no answer within %s: %w", limit, context.DeadlineExceeded))
}

// DeployedWeb is a web app of a DeployedApp.
type DeployedWeb struct {
	App  DeployedApp
	Name string
	// Timeout is how long a call waits for the whole answer; two minutes when
	// zero.
	Timeout time.Duration
}

// Request sends one request to the web app.
func (w DeployedWeb) Request(ctx context.Context, r WebRequest) (*Response, error) {
	web := Web{app: NewApp(w.App.Name), name: w.Name, options: WebOptions{HTTPOptions: HTTPOptions{Timeout: w.Timeout}}}
	ctx, end := answeredWithin(w.App.in(ctx), w.Timeout)
	defer end()
	return web.Request(ctx, r, Target{Via: ViaDeployed})
}

// CallRoute sends a request to one route of a web app and reads its answer as
// DeployedEndpoint.Request does. In is a struct whose tags say where each
// field goes: `path:"name"`, `query:"name"`, `header:"name"` or `body:"json"`,
// with ",omitzero" for one that is left out when it is zero.
func CallRoute[Out any](ctx context.Context, web DeployedWeb, method, path string, in any) (Out, error) {
	request := WebRequest{Method: method, Path: path, Query: url.Values{}, Headers: http.Header{}}
	given := reflect.ValueOf(in)
	if given.Kind() != reflect.Struct {
		var none Out
		return none, fmt.Errorf("%s %s: its input is a struct, not %T", method, path, in)
	}
	for field, value := range given.Fields() {
		if err := request.place(field, value); err != nil {
			var none Out
			return none, fmt.Errorf("%s %s: field %s: %w", method, path, field.Name, err)
		}
	}
	return readAnswer[Out](web.Request(ctx, request))
}

func (r *WebRequest) place(field reflect.StructField, value reflect.Value) error {
	for _, location := range []string{"path", "query", "header", "body"} {
		tag, found := field.Tag.Lookup(location)
		if !found {
			continue
		}
		name, omitzero := strings.CutSuffix(tag, ",omitzero")
		if omitzero && value.IsZero() {
			return nil
		}
		if location == "body" {
			r.JSON = value.Interface()
			return nil
		}
		texts, err := parameterTexts(value.Interface())
		if err != nil {
			return err
		}
		switch location {
		case "path":
			r.Path = strings.ReplaceAll(r.Path, "{"+name+"}", url.PathEscape(strings.Join(texts, ",")))
		case "query":
			r.Query[name] = append(r.Query[name], texts...)
		case "header":
			if len(texts) > 0 {
				r.Headers.Set(name, strings.Join(texts, ","))
			}
		}
		return nil
	}
	return errors.New("no tag says where it goes")
}

func parameterTexts(value any) ([]string, error) {
	encoded, err := jsonv2.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode it: %w", err)
	}
	items := []jsontext.Value{encoded}
	if items[0].Kind() == jsontext.KindBeginArray {
		if err := jsonv2.Unmarshal(encoded, &items); err != nil {
			return nil, fmt.Errorf("encode its items: %w", err)
		}
	}
	var texts []string
	for _, item := range items {
		text := []byte(item)
		if item.Kind() == jsontext.KindNull {
			continue
		}
		if item.Kind() == jsontext.KindString {
			if text, err = jsontext.AppendUnquote(nil, item); err != nil {
				return nil, fmt.Errorf("encode it: %w", err)
			}
		}
		texts = append(texts, string(text))
	}
	return texts, nil
}

func readAnswer[Out any](response *Response, err error) (Out, error) {
	var value Out
	if err != nil {
		return value, err
	}
	if whole, ok := any(&value).(**Response); ok {
		*whole = response
		return value, nil
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return value, refusal(&http.Response{
			StatusCode: response.StatusCode, Body: io.NopCloser(bytes.NewReader(response.Body)),
		})
	}
	switch into := any(&value).(type) {
	case *None:
	case *[]byte:
		*into = response.Body
	case *jsontext.Value:
		if *into = response.Body; !response.isJSON() {
			*into, err = jsontext.AppendQuote(nil, response.Body)
		}
	default:
		target := reflect.ValueOf(into).Elem()
		if !response.isJSON() && readsText(target.Type()) {
			setText(target, string(response.Body))
			return value, nil
		}
		if len(response.Body) > 0 {
			err = response.JSON(into)
		}
	}
	return value, err
}

func readsText(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return (t.Kind() == reflect.String || t == reflect.TypeFor[any]()) && !ownsJSON(t)
}

func setText(target reflect.Value, text string) {
	if target.Kind() == reflect.Pointer {
		target.Set(reflect.New(target.Type().Elem()))
		target = target.Elem()
	}
	if target.Kind() == reflect.Interface {
		target.Set(reflect.ValueOf(text))
		return
	}
	target.SetString(text)
}

// DateTime is a date and a time of day in no particular zone, written as
// 2006-01-02T15:04:05. One that is read is in UTC; one that is sent is what its
// own clock shows, without its offset. A moment is a time.Time.
type DateTime struct{ time.Time }

const wallClock = "2006-01-02T15:04:05.999999999"

func (t DateTime) MarshalJSON() ([]byte, error) { return []byte(t.Format(`"` + wallClock + `"`)), nil }

func (t *DateTime) UnmarshalJSON(data []byte) error {
	read, err := readTime(data, wallClock)
	t.Time = read
	return err
}

// Date is a day, written as 2006-01-02.
type Date struct{ time.Time }

func (d Date) MarshalJSON() ([]byte, error) { return []byte(d.Format(`"` + time.DateOnly + `"`)), nil }

func (d *Date) UnmarshalJSON(data []byte) error {
	read, err := readTime(data, time.DateOnly)
	d.Time = read
	return err
}

func readTime(data []byte, layouts ...string) (time.Time, error) {
	var text string
	if err := jsonv2.Unmarshal(data, &text); err != nil {
		return time.Time{}, fmt.Errorf("read a time: %w", err)
	}
	var refused error
	for _, layout := range layouts {
		read, err := time.Parse(layout, text)
		if err == nil {
			return read, nil
		}
		refused = errors.Join(refused, err)
	}
	return time.Time{}, refused
}

package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type Platform interface {
	Call(ctx context.Context, t *testing.T, call Call) Outcome
	// URL is where the HTTP workload answers through Client.
	URL(t *testing.T, workload string) string
	Client() *http.Client
	Header() http.Header
	RequestOutput(t *testing.T, workload, request string) Output
	API() Client
}

type Ran struct {
	Stdout, Stderr []byte
	Err            error
}

type Output struct{ Stdout, Stderr []string }

type Outcome struct {
	Result  json.RawMessage
	Failure *apitypes.TaskFailure
	Output  Output
}

// Bounded ends in time for t to interrupt its program and report what it
// printed before the whole run is out of time. A case is many waits, so how
// long it takes says how fast the machine is, not whether an SDK is right.
func Bounded(t *testing.T) context.Context {
	t.Helper()
	ctx := t.Context()
	if end, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end.Add(-2*interruptGrace))
		t.Cleanup(cancel)
	}
	return ctx
}

var definedAt = regexp.MustCompile(`\bapp\.[a-z]+:[0-9]+`)

func Check(t *testing.T, p Platform, language Language, cases []Case) {
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			switch {
			case c.Call != nil:
				checkCall(t, p, *c.Call)
			case c.Together != nil:
				// Calls may wait for each other, so -parallel, which is a small
				// machine's cores, must not hold one back.
				var calls sync.WaitGroup
				for _, call := range c.Together {
					calls.Go(func() { t.Run(string(call.Input), func(t *testing.T) { checkCall(t, p, call) }) })
				}
				calls.Wait()
			case c.InOrder != nil:
				for _, call := range c.InOrder {
					checkCall(t, p, call)
				}
			case c.Contract != nil:
				checkContract(t, p, *c.Contract)
			case c.Request != nil:
				checkRequest(t, p, *c.Request)
			case c.Socket != nil:
				checkSocket(t, p, *c.Socket)
			case c.Laptop != nil:
				checkLaptop(t, p, language, *c.Laptop)
			case c.Exported != nil:
				checkExported(t, p, language, c.Exported)
			case c.Command != nil:
				ran := p.API().Run(Bounded(t), language.dir, append([]string{"lazycloud"}, c.Command.Args...)...)
				if c.Command.Fails != "" {
					checkRefused(t, ran, c.Command.Fails)
					return
				}
				checkPrinted(t, ran, c.Command.Want)
			case c.Refused != nil:
				for definition, mentions := range c.Refused {
					t.Run(definition, func(t *testing.T) {
						t.Parallel()
						ran := p.API().Run(Bounded(t), filepath.Join(language.dir, "refused"), "env", "CONFORMANCE_REFUSED="+definition, "lazycloud", "deploy")
						checkRefused(t, ran, mentions)
						if !definedAt.Match(ran.Stderr) {
							t.Errorf("the refusal does not name the definition's file and line:\n%s", ran.Stderr)
						}
					})
				}
			default:
				t.Fatal("the case checks nothing")
			}
		})
	}
}

func checkLaptop(t *testing.T, p Platform, language Language, c Laptop) {
	t.Helper()
	ctx, interrupt := context.WithCancel(Bounded(t))
	defer interrupt()
	command := []string{"env"}
	for name, value := range c.Env {
		command = append(command, name+"="+value)
	}
	api := p.API()
	if c.Fault != nil {
		fault := c.Fault.between(t, api, interrupt)
		defer fault.check(t, api)
		api.Endpoint = fault.endpoint
	}
	if c.Previewed != "" {
		command = append(command, "CONFORMANCE_PREVIEW="+api.preview(t, c.Previewed))
	}
	ran := api.Run(ctx, language.dir, append(append(command, language.Laptop...), c.Part)...)
	checkMentions(t, string(ran.Stderr), c.StderrMentions)
	switch {
	case c.Want != nil:
		checkPrinted(t, ran, c.Want)
	case ran.Err == nil:
		t.Errorf("it ended well and printed %s; want it to fail", ran.Stdout)
	}
	if c.Stores != nil {
		var source apitypes.SourceUpload
		if p.API().send(ctx, t, http.MethodPost, "sources", c.Stores, &source); !source.Present {
			t.Errorf("the workspace has no source archive %s", c.Stores)
		}
	}
}

func checkExported(t *testing.T, p Platform, language Language, want json.RawMessage) {
	t.Helper()
	ctx, program := Bounded(t), filepath.Join(language.Copy(t), "_exported")
	site, err := filepath.Abs(filepath.Join(language.dir, "..", "site.json"))
	if err != nil {
		t.Fatal(err)
	}
	for app, openapi := range map[string][]string{AppName: {"--openapi", "site=" + site}, ReferenceApp: nil} {
		command := append([]string{"lazycloud", "app", "export", app, "--language", language.Name}, openapi...)
		if ran := p.API().Run(ctx, program, command...); ran.Err != nil {
			t.Fatalf("%v:\n%s%s", ran.Err, ran.Stdout, ran.Stderr)
		}
	}
	checkPrinted(t, p.API().Run(ctx, program, language.Laptop...), want)
}

func checkMentions(t *testing.T, stderr, mentions string) {
	t.Helper()
	if !strings.Contains(stderr, mentions) {
		t.Errorf("stderr does not mention %q:\n%s", mentions, stderr)
	}
}

func checkPrinted(t *testing.T, ran Ran, want json.RawMessage) {
	t.Helper()
	if ran.Err != nil {
		t.Fatalf("%v:\n%s%s", ran.Err, ran.Stdout, ran.Stderr)
	}
	checkJSON(t, "printed", ran.Stdout, want)
}

func checkRefused(t *testing.T, ran Ran, mentions string) {
	t.Helper()
	if ran.Err == nil {
		t.Fatalf("it was accepted; want a refusal that mentions %q:\n%s", mentions, ran.Stdout)
	}
	// The CLI wraps what it says into a box, and each language spells an
	// option's name its own way.
	words := strings.FieldsFunc(strings.ToLower(string(ran.Stderr)), func(r rune) bool { return unicode.IsSpace(r) || r == '│' })
	if !strings.Contains(strings.Join(words, " "), mentions) {
		t.Errorf("the refusal does not mention %q:\n%s", mentions, ran.Stderr)
	}
}

func checkCall(t *testing.T, p Platform, c Call) {
	t.Helper()
	got := p.Call(Bounded(t), t, c)
	switch want := c.Want.Failure; {
	case want == nil && got.Failure != nil:
		t.Errorf("failed: %+v; want %s\nstderr: %s", *got.Failure, c.Want.Result, strings.Join(got.Output.Stderr, "\n"))
	case want == nil:
		checkJSON(t, "result", got.Result, c.Want.Result)
	case got.Failure == nil:
		t.Errorf("returned %s; want the failure %+v", got.Result, *want)
	default:
		checkFailure(t, *got.Failure, *want)
	}
	checkOutput(t, got.Output, c.Want.Stdout, c.Want.Stderr)
	checkMentions(t, strings.Join(got.Output.Stderr, "\n"), c.Want.StderrMentions)
}

func checkFailure(t *testing.T, got apitypes.TaskFailure, want WantFailure) {
	t.Helper()
	if got.Kind != want.Kind {
		t.Errorf("failure kind %q (%s); want %q", got.Kind, got.Message, want.Kind)
	}
	if want.Type != "" && (got.Type == nil || *got.Type != want.Type) {
		t.Errorf("failure type %v; want %q", got.Type, want.Type)
	}
	if want.Message != "" && got.Message != want.Message {
		t.Errorf("failure message %q; want %q", got.Message, want.Message)
	}
	if !strings.Contains(got.Message, want.Mentions) {
		t.Errorf("failure message %q does not mention %q", got.Message, want.Mentions)
	}
	if want.Traceback && (got.Traceback == nil || *got.Traceback == "") {
		t.Error("the failure has no traceback")
	}
}

func checkOutput(t *testing.T, got Output, stdout, stderr []string) {
	t.Helper()
	if stdout != nil && !slices.Equal(got.Stdout, stdout) {
		t.Errorf("stdout:\n%s\nwant:\n%s", strings.Join(got.Stdout, "\n"), strings.Join(stdout, "\n"))
	}
	if stderr != nil && !slices.Equal(got.Stderr, stderr) {
		t.Errorf("stderr:\n%s\nwant:\n%s", strings.Join(got.Stderr, "\n"), strings.Join(stderr, "\n"))
	}
}

func checkJSON(t *testing.T, what string, got, want json.RawMessage) {
	t.Helper()
	if !sameJSON(got, want) {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
	}
}

func checkContract(t *testing.T, p Platform, c Contract) {
	t.Helper()
	// Parameters stay maps: a decoded struct cannot tell a null default from
	// an absent one.
	var contract struct {
		Parameters []map[string]json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal(p.API().Workloads(t, AppName)[c.Workload].Contract(t), &contract); err != nil {
		t.Fatal(err)
	}
	stored := map[string]map[string]json.RawMessage{}
	for _, parameter := range contract.Parameters {
		maps.DeleteFunc(parameter, func(key string, _ json.RawMessage) bool {
			return key != "name" && key != "kind" && key != "required" && key != "default"
		})
		name := string(parameter["name"])
		delete(parameter, "name")
		stored[strings.Trim(name, `"`)] = parameter
	}
	for name, want := range c.Parameters {
		got, err := json.Marshal(stored[name])
		if err != nil {
			t.Fatal(err)
		}
		checkJSON(t, "parameter "+name, got, want)
	}
}

func checkRequest(t *testing.T, p Platform, c Request) {
	t.Helper()
	body := []byte(c.Body)
	switch {
	case c.JSON != nil:
		body = c.JSON
	case c.Bytes > 0:
		body = make([]byte, c.Bytes)
	}
	req, err := http.NewRequestWithContext(Bounded(t), c.Method, strings.TrimSuffix(p.URL(t, c.Workload), "/")+c.Path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = p.Header()
	for name, value := range c.Headers {
		req.Header.Set(name, value)
	}
	resp, err := p.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != c.Want.Status {
		text, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d; want %d: %s", resp.StatusCode, c.Want.Status, text)
	}
	for name, want := range c.Want.Headers {
		if got := resp.Header.Get(name); got != want {
			t.Errorf("%s: %q; want %q", name, got, want)
		}
	}
	if c.Want.Starts != "" {
		start := make([]byte, len(c.Want.Starts))
		if _, err := io.ReadFull(resp.Body, start); err != nil || string(start) != c.Want.Starts {
			t.Errorf("the response starts %q (%v); want %q", start, err, c.Want.Starts)
		}
		if c.Want.Cut {
			if rest, err := io.ReadAll(resp.Body); err == nil {
				t.Errorf("a response cut off after %q ends with %q as a whole one does", start, rest)
			}
		}
		return
	}
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if c.Want.Text != nil && string(text) != *c.Want.Text {
		t.Errorf("body %q; want %q", text, *c.Want.Text)
	}
	if c.Want.JSON != nil {
		checkJSON(t, "body", text, c.Want.JSON)
	}
	if !strings.Contains(string(text), c.Want.Mentions) {
		t.Errorf("body %q does not mention %q", text, c.Want.Mentions)
	}
	checkRequestOutput(t, p, c.Workload, resp.Header.Get("X-Request-Id"), c.Want.Stdout, c.Want.Stderr, c.Want.StderrMentions)
}

func checkSocket(t *testing.T, p Platform, c Socket) {
	t.Helper()
	ctx, header := Bounded(t), p.Header()
	for name, value := range c.Headers {
		header.Set(name, value)
	}
	sockets := make([]*websocket.Conn, max(1, c.Connections))
	request := ""
	for n := range sockets {
		socket, resp, err := websocket.Dial(ctx, strings.TrimSuffix(p.URL(t, c.Workload), "/")+c.Path, //nolint:bodyclose // the connection is the body
			&websocket.DialOptions{HTTPClient: p.Client(), HTTPHeader: header})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = socket.CloseNow() }()
		sockets[n], request = socket, resp.Header.Get("X-Request-Id")
	}
	for _, turn := range c.Exchange {
		kind := websocket.MessageText
		if turn.Binary {
			kind = websocket.MessageBinary
		}
		for _, socket := range sockets {
			if err := socket.Write(ctx, kind, []byte(turn.Send)); err != nil {
				t.Fatal(err)
			}
		}
		for _, socket := range sockets {
			for _, want := range turn.Receive {
				sent, got, err := socket.Read(ctx)
				if err != nil {
					t.Fatalf("after %q: %v; want %q", turn.Send, err, want)
				}
				if sent != kind || string(got) != want && !sameJSON(got, []byte(want)) {
					t.Errorf("after %q: %s %q; want %s %q", turn.Send, sent, got, kind, want)
				}
			}
		}
	}
	for _, socket := range sockets {
		if c.Closes != 0 {
			_, got, err := socket.Read(ctx)
			if code := websocket.CloseStatus(err); int(code) != c.Closes {
				t.Errorf("after the exchange: %q, %v; want the close code %d", got, err, c.Closes)
			}
			if closed, ok := errors.AsType[websocket.CloseError](err); ok && !strings.Contains(closed.Reason, c.CloseMentions) {
				t.Errorf("closed with the reason %q, which does not mention %q", closed.Reason, c.CloseMentions)
			}
			continue
		}
		if err := socket.Close(websocket.StatusNormalClosure, ""); err != nil {
			t.Errorf("close: %v", err)
		}
	}
	checkRequestOutput(t, p, c.Workload, request, c.Stdout, nil, c.StderrMentions)
}

func checkRequestOutput(t *testing.T, p Platform, workload, request string, stdout, stderr []string, stderrMentions string) {
	t.Helper()
	if stdout == nil && stderr == nil && stderrMentions == "" {
		return
	}
	output := testkit.Await(t, "the request's output to arrive", func() (Output, bool) {
		got := p.RequestOutput(t, workload, request)
		return got, len(got.Stdout) >= len(stdout) && len(got.Stderr) >= len(stderr) &&
			strings.Contains(strings.Join(got.Stderr, "\n"), stderrMentions)
	})
	checkOutput(t, output, stdout, stderr)
}

func sameJSON(got, want []byte) bool {
	g, gotErr := exactJSON(got)
	w, wantErr := exactJSON(want)
	return gotErr == nil && wantErr == nil && reflect.DeepEqual(g, w)
}

type exactNumber string

func exactJSON(data []byte) (any, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, fmt.Errorf("read a JSON value: %w", err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	return exact(value), nil
}

func exact(value any) any {
	switch value := value.(type) {
	case json.Number:
		if number, ok := new(big.Rat).SetString(value.String()); ok {
			return exactNumber(number.RatString())
		}
	case []any:
		for i, item := range value {
			value[i] = exact(item)
		}
	case map[string]any:
		for key, item := range value {
			value[key] = exact(item)
		}
	}
	return value
}

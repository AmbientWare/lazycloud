package conformance

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// Platform runs one language's deployed app.
type Platform interface {
	// Call runs one task to its end.
	Call(t *testing.T, call Call) Outcome
	// Contract is the function's client contract as the API answers it.
	Contract(t *testing.T, workload string) json.RawMessage
	// URL is where the HTTP workload answers through Client.
	URL(t *testing.T, workload string) string
	Client() *http.Client
	Header() http.Header
	// RequestOutput is what the workload wrote so far for one request.
	RequestOutput(t *testing.T, workload, request string) Output
	// Laptop runs one part of the program outside a container.
	Laptop(t *testing.T, part string) []byte
}

// Output is the lines written to each stream.
type Output struct{ Stdout, Stderr []string }

// Outcome is a finished task.
type Outcome struct {
	Result  json.RawMessage
	Failure *apitypes.TaskFailure
	Output  Output
}

// Check runs cases against p, all at once.
func Check(t *testing.T, p Platform, cases []Case) {
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			switch {
			case c.Call != nil:
				checkCall(t, p, *c.Call)
			case c.Together != nil:
				for _, call := range c.Together {
					t.Run(string(call.Input), func(t *testing.T) {
						t.Parallel()
						checkCall(t, p, call)
					})
				}
			case c.Contract != nil:
				checkContract(t, p, *c.Contract)
			case c.Request != nil:
				checkRequest(t, p, *c.Request)
			case c.Socket != nil:
				checkSocket(t, p, *c.Socket)
			case c.Laptop != nil:
				checkJSON(t, "the program's report", p.Laptop(t, c.Laptop.Part), c.Laptop.Want)
			default:
				t.Fatal("the case checks nothing")
			}
		})
	}
}

func checkCall(t *testing.T, p Platform, c Call) {
	t.Helper()
	got := p.Call(t, c)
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
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Errorf("%s is not JSON: %v: %s", what, err, got)
		return
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("the case's %s is not JSON: %v", what, err)
	}
	if !reflect.DeepEqual(g, w) {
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
	if err := json.Unmarshal(p.Contract(t, c.Workload), &contract); err != nil {
		t.Fatal(err)
	}
	stored := map[string]map[string]json.RawMessage{}
	for _, parameter := range contract.Parameters {
		maps.DeleteFunc(parameter, func(key string, _ json.RawMessage) bool {
			return key != "name" && key != "required" && key != "default"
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
	req, err := http.NewRequestWithContext(t.Context(), c.Method, strings.TrimSuffix(p.URL(t, c.Workload), "/")+c.Path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = p.Header()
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
	if c.Want.Stdout == nil && c.Want.Stderr == nil {
		return
	}
	request := resp.Header.Get("X-Request-Id")
	output := testkit.Await(t, "the request's output to arrive", func() (Output, bool) {
		got := p.RequestOutput(t, c.Workload, request)
		return got, len(got.Stdout) >= len(c.Want.Stdout) && len(got.Stderr) >= len(c.Want.Stderr)
	})
	checkOutput(t, output, c.Want.Stdout, c.Want.Stderr)
}

func checkSocket(t *testing.T, p Platform, c Socket) {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), strings.TrimSuffix(p.URL(t, c.Workload), "/")+c.Path, //nolint:bodyclose // the connection is the body
		&websocket.DialOptions{HTTPClient: p.Client(), HTTPHeader: p.Header()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.CloseNow() }()
	for _, turn := range c.Exchange {
		if err := conn.Write(t.Context(), websocket.MessageText, []byte(turn.Send)); err != nil {
			t.Fatal(err)
		}
		for _, want := range turn.Receive {
			_, got, err := conn.Read(t.Context())
			if err != nil {
				t.Fatalf("after %q: %v; want %q", turn.Send, err, want)
			}
			if string(got) != want && !sameJSON(got, []byte(want)) {
				t.Errorf("after %q: %q; want %q", turn.Send, got, want)
			}
		}
	}
	if err := conn.Close(websocket.StatusNormalClosure, ""); err != nil {
		t.Errorf("close: %v", err)
	}
}

func sameJSON(got, want []byte) bool {
	var g, w any
	return json.Unmarshal(got, &g) == nil && json.Unmarshal(want, &w) == nil && reflect.DeepEqual(g, w)
}

// Package conformance holds the results every language's SDK must give: one
// app per language with the same workloads, and one table of cases with one
// expected value each. A Platform runs an app's workloads; Check runs the
// table against it. languages.json registers the apps, cases.json is the
// table, and names.json the names every SDK has.
package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

const AppName = "conformance"

type Language struct {
	Name   string `json:"-"`
	dir    string
	Laptop []string `json:"laptop"`
	// Names prints the public names of the language's SDK, for names.json.
	Names []string `json:"names"`
	// Program is where the source archive holds a compiled program.
	Program string          `json:"program"`
	Links   []string        `json:"links"`
	Image   json.RawMessage `json:"image"`
}

func (l Language) Copy(t testing.TB) string {
	t.Helper()
	repository, err := filepath.Abs(filepath.Join(l.dir, "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	programs := filepath.Join(root, "conformance", l.Name)
	if err := os.CopyFS(programs, os.DirFS(l.dir)); err != nil {
		t.Fatal(err)
	}
	for _, link := range l.Links {
		if err := os.Symlink(filepath.Join(repository, link), filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	return programs
}

func Languages(dir string) ([]Language, error) {
	var registered map[string]Language
	if err := read(filepath.Join(dir, "languages.json"), &registered); err != nil {
		return nil, err
	}
	languages := make([]Language, 0, len(registered))
	for name, language := range registered {
		language.Name, language.dir = name, filepath.Join(dir, name)
		languages = append(languages, language)
	}
	return languages, nil
}

// ReferenceApp is deployed beside every language's app, so that each calls and
// is called by the same other program. It is the Python file reference/app.py.
const ReferenceApp = "conformance_reference"

// Case sets one of Call, Together, InOrder, Contract, Request, Socket, Laptop,
// Exported, Command and Refused.
type Case struct {
	Name string `json:"name"`
	// Containers marks a case that only the whole platform can run: its
	// workload starts others, uses the platform from inside its container or
	// is reached through the edge.
	Containers bool              `json:"containers"`
	Call       *Call             `json:"call"`
	Together   []Call            `json:"together"`
	InOrder    []Call            `json:"in_order"`
	Contract   *Contract         `json:"contract"`
	Request    *Request          `json:"request"`
	Socket     *Socket           `json:"socket"`
	Laptop     *Laptop           `json:"laptop"`
	Exported   json.RawMessage   `json:"exported"`
	Command    *Command          `json:"command"`
	Refused    map[string]string `json:"refused"`
}

// Cases are the cases that need containers, or the others.
func Cases(dir string, containers bool) ([]Case, error) {
	var cases []Case
	err := read(filepath.Join(dir, "cases.json"), &cases)
	return slices.DeleteFunc(cases, func(c Case) bool { return c.Containers != containers }), err
}

func read(path string, into any) error {
	data, err := os.ReadFile(path) //nolint:gosec // a file of this package
	if err != nil {
		return fmt.Errorf("read the conformance suite: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return nil
}

// Call is one task of a function, in ReferenceApp when Reference is set.
type Call struct {
	Reference bool            `json:"reference"`
	Workload  string          `json:"workload"`
	Input     json.RawMessage `json:"input"`
	Want      WantCall        `json:"want"`
}

// WantCall is how the task ends. Stdout and Stderr are every line its
// attempts wrote, unchecked when absent, and StderrMentions a part of Stderr.
type WantCall struct {
	Result         json.RawMessage `json:"result"`
	Failure        *WantFailure    `json:"failure"`
	Stdout         []string        `json:"stdout"`
	Stderr         []string        `json:"stderr"`
	StderrMentions string          `json:"stderr_mentions"`
}

// WantFailure leaves unchecked what it does not set.
type WantFailure struct {
	Kind      apitypes.FailureKind `json:"kind"`
	Type      string               `json:"type"`
	Message   string               `json:"message"`
	Mentions  string               `json:"mentions"`
	Traceback bool                 `json:"traceback"`
}

// Contract is what a function's stored client contract says about whether
// each parameter is required and what it defaults to.
type Contract struct {
	Workload   string                     `json:"workload"`
	Parameters map[string]json.RawMessage `json:"parameters"`
}

// Request is one HTTP request. Path is appended to the workload's URL, and
// Bytes sends a body of that size.
type Request struct {
	Workload string            `json:"workload"`
	Method   string            `json:"method"`
	Path     string            `json:"path"`
	Headers  map[string]string `json:"headers"`
	JSON     json.RawMessage   `json:"json"`
	Body     string            `json:"body"`
	Bytes    int               `json:"bytes"`
	Want     WantResponse      `json:"want"`
}

// WantResponse leaves unchecked what it does not set. Starts is the beginning
// of a response that never ends, or that its connection cuts off when Cut is
// set. Mentions is a part of the body.
type WantResponse struct {
	Status         int               `json:"status"`
	Headers        map[string]string `json:"headers"`
	Text           *string           `json:"text"`
	JSON           json.RawMessage   `json:"json"`
	Starts         string            `json:"starts"`
	Cut            bool              `json:"cut"`
	Mentions       string            `json:"mentions"`
	Stdout         []string          `json:"stdout"`
	Stderr         []string          `json:"stderr"`
	StderrMentions string            `json:"stderr_mentions"`
}

// Socket is one conversation, or as many at once as Connections says. Closes
// is the code the workload closes with after the exchange; without it the
// caller closes, and Stdout is every line the connection then wrote.
// StderrMentions is a part of what it wrote to stderr.
type Socket struct {
	Workload       string            `json:"workload"`
	Path           string            `json:"path"`
	Headers        map[string]string `json:"headers"`
	Connections    int               `json:"connections"`
	Exchange       []Turn            `json:"exchange"`
	Closes         int               `json:"closes"`
	Stdout         []string          `json:"stdout"`
	StderrMentions string            `json:"stderr_mentions"`
}

type Turn struct {
	Binary  bool     `json:"binary"`
	Send    string   `json:"send"`
	Receive []string `json:"receive"`
}

// Laptop is one part of the app's program, run with Env added to its
// environment. A preview of the function Previewed names lives meanwhile, and
// its release is CONFORMANCE_PREVIEW. Without Want the part fails.
type Laptop struct {
	Part           string            `json:"part"`
	Env            map[string]string `json:"env"`
	Previewed      string            `json:"previewed"`
	Fault          *Fault            `json:"fault"`
	Want           json.RawMessage   `json:"want"`
	StderrMentions string            `json:"stderr_mentions"`
}

// Fault is what happens to one of the part's API operations. Lost performs it
// once and drops its answer; Interrupted interrupts the program when it asks,
// or for an operation that submits, once the answer is there; Paged makes each
// of its pages hold one item; Failed answers it with a 500 once.
type Fault struct {
	Failed      string `json:"failed"`
	Lost        string `json:"lost"`
	Interrupted string `json:"interrupted"`
	Paged       string `json:"paged"`
}

type Command struct {
	Args  []string        `json:"args"`
	Want  json.RawMessage `json:"want"`
	Fails string          `json:"fails"`
}

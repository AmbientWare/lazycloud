// Package conformance holds the results every language's SDK must give: one
// app per language with the same workloads, and one table of cases with one
// expected value each. A Platform runs an app's workloads; Check runs the
// table against it. languages.json registers the apps, cases.json is the
// table.
package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

// AppName is the name every language's app has.
const AppName = "conformance"

// Language is one language's app, in the directory of its name.
type Language struct {
	Name string `json:"-"`
	// App and Options are what `lazycloud deploy` takes there: the app the
	// cases call, and the one that sets every option.
	App     string `json:"app"`
	Options string `json:"options"`
	// Laptop runs one part of the app's program outside a container and
	// prints what it saw as JSON.
	Laptop []string `json:"laptop"`
	// Program is where the source archive holds a compiled program.
	Program string `json:"program"`
}

// Languages reads the registered apps from the package's directory.
func Languages(dir string) ([]Language, error) {
	var registered map[string]Language
	if err := read(filepath.Join(dir, "languages.json"), &registered); err != nil {
		return nil, err
	}
	languages := make([]Language, 0, len(registered))
	for name, language := range registered {
		language.Name = name
		languages = append(languages, language)
	}
	return languages, nil
}

// ReferenceApp is deployed beside every language's app, so that each calls and
// is called by the same other program. It is the Python file reference/app.py.
const ReferenceApp = "conformance_reference"

// Case sets one of Call, Together, Contract, Request, Socket and Laptop.
type Case struct {
	Name string `json:"name"`
	// Containers marks a case whose workload starts others or uses the
	// platform from inside its container.
	Containers bool      `json:"containers"`
	Call       *Call     `json:"call"`
	Together   []Call    `json:"together"`
	Contract   *Contract `json:"contract"`
	Request    *Request  `json:"request"`
	Socket     *Socket   `json:"socket"`
	Laptop     *Laptop   `json:"laptop"`
}

// Cases reads the table from the package's directory.
func Cases(dir string) ([]Case, error) {
	var cases []Case
	return cases, read(filepath.Join(dir, "cases.json"), &cases)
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
// attempts wrote, unchecked when absent.
type WantCall struct {
	Result  json.RawMessage `json:"result"`
	Failure *WantFailure    `json:"failure"`
	Stdout  []string        `json:"stdout"`
	Stderr  []string        `json:"stderr"`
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
	Workload string          `json:"workload"`
	Method   string          `json:"method"`
	Path     string          `json:"path"`
	JSON     json.RawMessage `json:"json"`
	Body     string          `json:"body"`
	Bytes    int             `json:"bytes"`
	Want     WantResponse    `json:"want"`
}

// WantResponse leaves unchecked what it does not set. Starts is the beginning
// of a response that never ends.
type WantResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Text    *string           `json:"text"`
	JSON    json.RawMessage   `json:"json"`
	Starts  string            `json:"starts"`
	Stdout  []string          `json:"stdout"`
	Stderr  []string          `json:"stderr"`
}

// Socket is one WebSocket connection's messages.
type Socket struct {
	Workload string `json:"workload"`
	Path     string `json:"path"`
	Exchange []struct {
		Send    string   `json:"send"`
		Receive []string `json:"receive"`
	} `json:"exchange"`
}

// Laptop is one part of the app's program run outside a container.
type Laptop struct {
	Part string          `json:"part"`
	Want json.RawMessage `json:"want"`
}

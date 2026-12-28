// Package runtimes defines the SDK runtimes a workload's handler can be
// written with: how each one's runner starts, how it names handlers and what
// it needs of the image.
package runtimes

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

type Runtime interface {
	Command() []string
	// Check refuses a resolved spec this runtime cannot run.
	Check(spec apitypes.WorkloadSpec) error
	// Derived is a pattern, as path.Match reads it, of the files running a
	// source file leaves in the workspace that would outlive an edit of it;
	// empty for none.
	Derived(source string) string
}

// ErrUnknown marks a workload whose runtime this platform does not run.
var ErrUnknown = errors.New("unknown runtime")

func Of(kind apitypes.Runtime) (Runtime, error) {
	switch kind {
	case apitypes.Python:
		return python{}, nil
	case apitypes.Go:
		return golang{}, nil
	}
	return nil, fmt.Errorf("%w %q", ErrUnknown, kind)
}

func checkReferences(spec apitypes.WorkloadSpec, pattern *regexp.Regexp, form string) error {
	h := spec.LifecycleHooks
	for _, reference := range slices.Concat([]string{*spec.Handler}, *h.OnStart, *h.OnRunning, *h.OnSuccess, *h.OnError, *h.OnRetry, *h.OnFailure, *h.OnFinish, *h.OnStop) {
		if !pattern.MatchString(reference) {
			return fmt.Errorf("handler or hook %q is not %s", reference, form)
		}
	}
	return nil
}

var pythonReference = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*:[A-Za-z_][A-Za-z0-9_.]*$`)

type python struct{}

func (python) Command() []string { return []string{"python3", "-m", "runner"} }

func (python) Check(spec apitypes.WorkloadSpec) error {
	if spec.Image.PythonVersion == nil {
		return errors.New("a python handler needs an image with Python, named by image.python_version")
	}
	return checkReferences(spec, pythonReference, "module:qualname")
}

// Derived names the bytecode Python caches for a module. Python trusts a
// cache whose source has the same size and modification second, so an edit
// within the second the old file was written would leave the old module
// running.
func (python) Derived(source string) string {
	module, ok := strings.CutSuffix(source, ".py")
	if !ok {
		return ""
	}
	dir, stem := path.Split(module)
	literal := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)
	return literal.Replace(dir+"__pycache__/"+stem) + ".*.pyc"
}

var goReference = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

const goProgram = ".lazycloud/app"

type golang struct{}

func (golang) Command() []string { return []string{"./" + goProgram} }

func (golang) Derived(string) string { return "" }

func (golang) Check(spec apitypes.WorkloadSpec) error {
	return checkReferences(spec, goReference, "a name the program registers")
}

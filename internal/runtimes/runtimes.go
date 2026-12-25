// Package runtimes defines the SDK runtimes a workload's handler can be
// written with: how each one's runner starts, how it names handlers and what
// it needs of the image.
package runtimes

import (
	"errors"
	"fmt"
	"regexp"
	"slices"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

type Runtime interface {
	Command() []string
	// Check refuses a resolved spec this runtime cannot run.
	Check(spec apitypes.WorkloadSpec) error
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
	for _, reference := range slices.Concat([]string{*spec.Handler}, *h.OnStart, *h.OnRunning, *h.OnSuccess, *h.OnError, *h.OnRetry, *h.OnFailure, *h.OnFinish) {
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

var goReference = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

// goProgram is where a go workload's source archive holds its program.
const goProgram = ".lazycloud/app"

type golang struct{}

func (golang) Command() []string { return []string{"./" + goProgram} }

func (golang) Check(spec apitypes.WorkloadSpec) error {
	if spec.Image.PythonVersion != nil {
		return errors.New("the go runtime takes an image without python_version")
	}
	return checkReferences(spec, goReference, "a name the program registers")
}

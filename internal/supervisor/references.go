package supervisor

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/runnerproto"
)

// A quote inside a JSON string is escaped, so in valid JSON this matches
// only a whole object, never text that looks like one.
var taskReference = regexp.MustCompile(`\{\s*"\$task"\s*:\s*"([0-9a-f-]{36})"\s*\}`)

// resolveReferences puts each upstream result in place of the reference the
// arguments make to it, so no runner has to know about them. An object naming
// a task the input does not depend on is the caller's own data.
func resolveReferences(input []byte, deps []*hostproto.DependencyResult) ([]byte, error) {
	if len(deps) == 0 {
		return input, nil
	}
	results := make(map[string]*hostproto.DependencyResult, len(deps))
	for _, dep := range deps {
		results[dep.GetTaskId()] = dep
	}
	var out bytes.Buffer
	add := func(part []byte) error {
		if out.Len()+len(part) > runnerproto.MaxPayloadBytes {
			return fmt.Errorf("the arguments with their upstream results exceed %d MiB", runnerproto.MaxPayloadBytes>>20)
		}
		out.Write(part)
		return nil
	}
	end := 0
	for _, at := range taskReference.FindAllSubmatchIndex(input, -1) {
		dep, ok := results[string(input[at[2]:at[3]])]
		if !ok {
			continue
		}
		if err := errors.Join(add(input[end:at[0]]), add(dep.GetData())); err != nil {
			return nil, err
		}
		end = at[1]
	}
	if err := add(input[end:]); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

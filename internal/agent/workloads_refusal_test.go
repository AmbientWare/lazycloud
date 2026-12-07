package agent

import (
	"testing"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAHostRefusesDockerContainersItCannotRun(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name       string
		docker     bool
		ociRuntime string
		allowed    bool
		runtimes   []string
		refused    bool
	}{
		{name: "runc without the privilege allowed", docker: true, ociRuntime: "runc", refused: true},
		{name: "runc with the privilege allowed", docker: true, ociRuntime: "runc", allowed: true},
		{name: "runsc with the Docker runtime", docker: true, ociRuntime: runtimeRunsc, runtimes: []string{runtimeRunsc, runtimeRunscDocker}},
		{name: "runsc without the Docker runtime", docker: true, ociRuntime: runtimeRunsc, runtimes: []string{runtimeRunsc}, refused: true},
		{name: "no Docker asked for", ociRuntime: runtimeRunsc, runtimes: []string{runtimeRunsc}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			spec := &hostproto.StartContainer{Docker: c.docker, Pod: &hostproto.PodWorkload{Command: []string{"docker", "info"}}}
			refusal := dockerRefusal(c.ociRuntime, c.allowed, c.runtimes)
			if err := startRefusal(spec, refusal); (err != nil) != c.refused {
				t.Fatalf("refusal %v, want refused %t", err, c.refused)
			}
		})
	}
}

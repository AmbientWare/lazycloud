package agent

import (
	"errors"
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
			if err := startRefusal(spec, refusal, false); (err != nil) != c.refused {
				t.Fatalf("refusal %v, want refused %t", err, c.refused)
			}
		})
	}
}

func TestAHostRunsOnlyTheWorkloadsOfItsRole(t *testing.T) {
	t.Parallel()
	function := &hostproto.StartContainer{Function: &hostproto.FunctionWorkload{Handler: "app:handler"}}
	pod := &hostproto.StartContainer{Pod: &hostproto.PodWorkload{Command: []string{"true"}}}
	database := &hostproto.StartContainer{Pod: &hostproto.PodWorkload{Database: true}}
	for _, c := range []struct {
		name         string
		spec         *hostproto.StartContainer
		databaseHost bool
		want         error
	}{
		{name: "a database on a general host", spec: database, want: errDatabaseOnGeneralHost},
		{name: "a database on a database host", spec: database, databaseHost: true},
		{name: "a pod on a database host", spec: pod, databaseHost: true, want: errWorkloadOnDatabaseHost},
		{name: "a function on a database host", spec: function, databaseHost: true, want: errWorkloadOnDatabaseHost},
		{name: "a pod on a general host", spec: pod},
		{name: "a function on a general host", spec: function},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if err := startRefusal(c.spec, "", c.databaseHost); !errors.Is(err, c.want) || (c.want == nil && err != nil) {
				t.Fatalf("refusal %v, want %v", err, c.want)
			}
		})
	}
}

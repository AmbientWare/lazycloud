package agent

import (
	"testing"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestDockerPodsNeedPrivilegeAllowedAndNoPolicy(t *testing.T) {
	t.Parallel()
	blocked := &hostproto.NetworkPolicy{Block: true}
	for _, c := range []struct {
		name       string
		docker     bool
		ociRuntime string
		allowed    bool
		network    *hostproto.NetworkPolicy
		refused    bool
	}{
		{name: "runc without the privilege allowed", docker: true, ociRuntime: "runc", refused: true},
		{name: "runc with the privilege allowed", docker: true, ociRuntime: "runc", allowed: true},
		{name: "runsc", docker: true, ociRuntime: runtimeRunsc},
		{name: "a blocked network", docker: true, ociRuntime: runtimeRunsc, network: blocked, refused: true},
		{name: "an allow list", docker: true, ociRuntime: "runc", allowed: true, network: &hostproto.NetworkPolicy{Allow: []string{"10.0.0.0/8"}}, refused: true},
		{name: "a blocked network without Docker", ociRuntime: "runc", network: blocked},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			spec := &hostproto.StartContainer{Docker: c.docker, Pod: &hostproto.PodWorkload{Command: []string{"docker", "info"}, Network: c.network}}
			if err := startRefusal(spec, c.ociRuntime, c.allowed); (err != nil) != c.refused {
				t.Fatalf("refusal %v, want refused %t", err, c.refused)
			}
		})
	}
}

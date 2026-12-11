//go:build hostruntime

package agent

import (
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/google/nftables"
	"github.com/google/uuid"
	"github.com/moby/moby/client"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestAnImagesHealthCheckRunsInNoContainer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.startAgent()
	session := e.session()
	control, accepted := echoListener(t, "tcp4", netip.AddrPortFrom(e.bridgeGateway(t), 0).String())
	host, port, _ := net.SplitHostPort(control)
	// Docker runs a health check from the moment a container starts, which
	// is before the agent has attached, isolated and filtered it.
	image := builtImage(t, "lazycloud-agent-test-health:"+uuid.NewString()[:8], fmt.Sprintf(
		"FROM %s\nHEALTHCHECK --interval=1ms --timeout=2s CMD bash -c 'touch /tmp/checked; echo > /dev/tcp/%s/%s'\n",
		copyOf(t, testImage), host, port), "--label", e.label())
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	start.GetStart().Image = image
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	inspect, err := e.docker.ContainerInspect(t.Context(), "lazycloud-"+id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, checked := testkit.Docker(t, "exec", "lazycloud-"+id, "test", "-e", "/tmp/checked")
	if health := inspect.Container.State.Health; health != nil || checked == nil || accepted() != 0 {
		t.Fatalf("the image's health check ran: Docker reports %+v, its marker exists: %t, and it opened %d connections to the host", health, checked == nil, accepted())
	}
}

// Not parallel: every agent removes the tables of agents that are gone, and
// the one this test leaves must stay until its own agent removes it.
func TestAnAdoptedContainerThatDoesNotAttachIsStoppedBeforeTheStaleTableGoes(t *testing.T) { //nolint:paralleltest // see above
	e := newEnv(t)
	first := e.startAgent()
	session := e.session()
	start := e.podCommand(&hostproto.PodWorkload{Command: []string{"sleep", "600"}})
	id := start.GetStart().GetContainerId()
	session.send(t, start)
	session.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_READY)
	first.stop()
	// On another network the container is isolated as before, and the
	// bridge table does not take it.
	name, network := "lazycloud-"+id, "lazycloud-test-"+uuid.NewString()[:8]
	testkit.MustDocker(t, "network", "create", "--label", e.label(), network)
	t.Cleanup(func() {
		_, _ = testkit.Docker(t, "rm", "-f", name)
		_, _ = testkit.Docker(t, "network", "rm", network)
	})
	testkit.MustDocker(t, "network", "connect", network, name)
	testkit.MustDocker(t, "network", "disconnect", dockerBridge, name)
	stale := staleTable(t)

	e.startAgent()
	next := e.session()
	testkit.Eventually(t, "the table whose agent is gone goes", func() bool {
		return !slices.Contains(bridgeTables(t, nftables.TableFamilyIPv4, bridgeTablePrefix), stale)
	})
	if running, err := testkit.Docker(t, "inspect", "-f", "{{.State.Running}}", name); err == nil && strings.TrimSpace(running) == "true" {
		t.Fatal("the stale table went while a container the agent adopted and did not attach still ran")
	}
	if exit := next.phase(t, id, hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit(); !strings.Contains(exit.GetMessage(), "network filter") {
		t.Fatalf("the container exited with %v; want the host's reason", exit)
	}
}

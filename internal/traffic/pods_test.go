package traffic_test

import (
	"bufio"
	"crypto/ed25519"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

func TestAPodTicketAdmitsOneConnectionToTheContainerAndPortItNames(t *testing.T) {
	t.Parallel()
	pod := traffictest.NewPodHost(t)
	soon := time.Now().Add(time.Minute)
	used := pod.Ticket(pod.Signer, pod.Workspace, soon)
	answer, conn := pod.Present(t, used)
	if answer != traffic.PodAdmitted {
		t.Fatalf("a fresh ticket was answered %d", answer)
	}
	traffictest.Echoed(t, conn, "ping")
	altered := func(offset int) []byte {
		ticket := pod.Ticket(pod.Signer, pod.Workspace, soon)
		ticket[offset] ^= 1
		return ticket
	}
	_, other, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, ticket := range map[string][]byte{
		"a ticket used before":                       used,
		"a ticket altered to name another container": altered(0),
		"a ticket altered to name another workspace": altered(16),
		"a ticket altered to name another port":      altered(33),
		"a ticket another key signed":                pod.Ticket(other, pod.Workspace, soon),
		"a ticket past the clock skew allowed":       pod.Ticket(pod.Signer, pod.Workspace, time.Now().Add(-2*hostproto.PodTicketSkew)),
		"a ticket for a container the host lacks":    hostproto.SignPodTicket(pod.Signer, uuid.New(), pod.Workspace, pod.Port, soon),
	} {
		if answer, _ := pod.Present(t, ticket); answer != traffic.PodRefused {
			t.Errorf("%s was answered %d; want it refused", name, answer)
		}
	}
	if answer, _ := pod.Present(t, pod.Ticket(pod.Signer, pod.Workspace, time.Now().Add(-time.Second))); answer != traffic.PodAdmitted {
		t.Error("a ticket was refused on a host whose clock runs a second ahead of the server's")
	}
}

func TestAWorkspaceAtItsShareOfAHostsPodConnectionsLeavesRoomForOthers(t *testing.T) {
	t.Parallel()
	pod := traffictest.NewPodHost(t)
	held := pod.Fill(t)
	answer, conn := pod.Present(t, pod.Ticket(pod.Signer, uuid.New(), time.Now().Add(time.Minute)))
	if answer != traffic.PodAdmitted {
		t.Fatalf("another workspace was answered %d while one held its whole share", answer)
	}
	traffictest.Echoed(t, conn, "ping")
	_ = held[0].Close()
	testkit.Eventually(t, "the workspace is admitted again after one of its connections ends", func() bool {
		answer, _ := pod.Present(t, pod.Ticket(pod.Signer, pod.Workspace, time.Now().Add(time.Minute)))
		return answer == traffic.PodAdmitted
	})
}

func TestAPodConnectionKeepsBytesSentWithTheUpgrade(t *testing.T) {
	t.Parallel()
	pod := traffictest.NewPodHost(t)
	id := uuid.New()
	early := traffictest.ListenSocket(t, filepath.Join(pod.Config.SocketDir, id.String()), traffic.ControlSocket)
	go func() {
		conn, err := early.Accept()
		if err != nil {
			return
		}
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: "+supervisor.TunnelProtocol+"\r\nConnection: Upgrade\r\n\r\nearly")
		_ = conn.Close()
	}()
	pod.Program.Tell(t, running(pod.Container, id.String()))
	answer, conn := pod.Present(t, hostproto.SignPodTicket(pod.Signer, id, pod.Workspace, 8000, time.Now().Add(time.Minute)))
	if answer != traffic.PodAdmitted {
		t.Fatalf("the ticket was answered %d", answer)
	}
	if got, _ := io.ReadAll(conn); string(got) != "early" {
		t.Fatalf("read %q after the upgrade", got)
	}
}

package agent

import (
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/traffic"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

// directTraffic runs a traffic program for a, which directs it as one an
// earlier agent started once the test says what a adopted.
func directTraffic(t *testing.T, a *Agent, server *hostServer, address string, logs io.Writer) {
	t.Helper()
	a.cfg.Server, a.cfg.ServerPlaintext, a.cfg.TrafficPath = address, true, os.Args[0]
	a.identity.HostToken = server.hostToken
	if err := a.traffic.configure(netip.MustParseAddr("127.0.0.1"), "", a.pods.identity); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(a.traffic.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := a.traffic.config
	config.Control = filepath.Join(a.traffic.dir, "earlier.sock")
	traffictest.Run(t, &config, logs)
	if err := a.traffic.open(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type logWatch struct {
	words string
	seen  chan struct{}
}

func (w logWatch) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.words) {
		select {
		case w.seen <- struct{}{}:
		default:
		}
	}
	return os.Stderr.Write(p)
}

func TestARequestWhileTheSupervisorIsAwayForACheckpointIsServedOnceItReattaches(t *testing.T) {
	t.Parallel()
	held := logWatch{words: "waits for the supervisor to reattach", seen: make(chan struct{}, 1)}
	server := newHostServer()
	a, conn := newTestAgent(t, server, os.Stderr)
	directTraffic(t, a, server, conn.Target(), held)
	c := a.newContainer(uuid.NewString(), "", 1, &hostproto.HttpServing{}, hostproto.ContainerPhase_CONTAINER_PHASE_STARTING)
	c.started = true
	a.containers[c.id] = c
	l, err := c.listenLink(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	c.link = l
	a.traffic.adopted()
	l.serve()
	t.Cleanup(func() { l.close(0) })
	front := func() *http.Server {
		return traffictest.ServeSocket(t, c.linkDir(), traffic.HTTPSocket, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "served") }))
	}
	ready := &hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Ready{Ready: &hostproto.SlotsReady{}}}
	away := front()
	stream, err := linkClient(t, l).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(ready); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			command, err := stream.Recv()
			if err != nil {
				t.Errorf("the supervisor was sent no detach: %v", err)
				return
			}
			if command.GetDetach() != nil {
				break
			}
		}
		_ = away.Close()
		_ = stream.Send(&hostproto.SupervisorMessage{Body: &hostproto.SupervisorMessage_Detached{Detached: &hostproto.Detached{}}})
	}()
	reattach, err := c.detachForCheckpoint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	request := server.data.Assign(t, &hostproto.RequestHead{ContainerId: c.id, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{Method: http.MethodGet, Uri: "/", Host: "app.example"}}})
	defer request.End()
	request.SendBody(t, nil)
	select {
	case <-held.seen:
	case <-t.Context().Done():
	}
	if err := reattach(); err != nil {
		t.Fatal(err)
	}
	front()
	back, err := linkClient(t, l).Connect(t.Context())
	if err == nil {
		err = back.Send(ready)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := request.Answer(t); got.Status != http.StatusOK || got.Body != "served" {
		t.Fatalf("a request sent while the supervisor was away for a checkpoint was answered %+v; want it held and served once the supervisor reattached", got)
	}
}

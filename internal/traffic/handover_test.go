package traffic_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic"
	"github.com/AmbientWare/lazycloud/internal/traffic/traffictest"
)

// call makes a container's API call and returns once server has it.
func call(t *testing.T, server *traffictest.API, dir, container string) grpc.BidiStreamingClient[hostproto.APIRequest, hostproto.APIResponse] {
	t.Helper()
	conn, err := grpc.NewClient("unix:"+filepath.Join(dir, traffic.APISocket), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	stream, err := hostproto.NewContainerTrafficClient(conn).API(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&hostproto.APIRequest{Head: &hostproto.APIRequestHead{Method: http.MethodGet, Target: "/v1/x"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case head := <-server.Asked:
		if head.GetContainerId() != container {
			t.Fatalf("the server was asked for container %q; want %q", head.GetContainerId(), container)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the container's API call did not reach the server")
	}
	return stream
}

func get(container string) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{
		Method: http.MethodGet, Uri: "/", Host: "app.example",
	}}}
}

func TestAProgramThatIsReplacedFinishesWhatItHoldsWhileTheNextTakesWhatIsNew(t *testing.T) {
	t.Parallel()
	server := traffictest.NewAPI()
	host := traffictest.NewPodHost(t, server.Register)
	dir := filepath.Join(host.Config.SocketDir, host.Container)
	asked, finish := make(chan struct{}, 8), make(chan struct{})
	traffictest.ServeSocket(t, dir, traffic.HTTPSocket, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked <- struct{}{}
		<-finish
		_, _ = io.WriteString(w, "served")
	}))
	ticket := func() []byte { return host.Ticket(host.Signer, host.Workspace, time.Now().Add(time.Minute)) }
	type held struct {
		request *traffictest.Call
		api     grpc.BidiStreamingClient[hostproto.APIRequest, hostproto.APIResponse]
	}
	hold := func() held {
		request := host.Edge.Assign(t, get(host.Container))
		request.SendBody(t, nil)
		<-asked
		return held{request: request, api: call(t, server, dir, host.Container)}
	}
	before := hold()
	_, pod := host.Present(t, ticket())
	traffictest.Echoed(t, pod, "before")

	next := traffictest.Start(t, host.Config, os.Stderr)
	next.Tell(t, host.State())
	next.Await(t, "it takes requests", (*hostproto.TrafficReport).GetListening)
	replaced := host.State()
	replaced.Superseded, replaced.Finish = true, true
	host.Program.Tell(t, replaced)

	host.Program.Await(t, "it takes no more requests", func(r *hostproto.TrafficReport) bool { return !r.GetListening() })
	after := hold()
	testkit.Eventually(t, "the host takes another pod connection", func() bool {
		answer, _, err := host.TryPresent(t, ticket())
		return err == nil && answer == traffic.PodAdmitted
	})
	select {
	case <-host.Program.Ended:
		t.Fatal("the replaced program ended with a request, an API call and a pod connection open")
	default:
	}
	close(finish)
	close(server.Answer)
	for name, h := range map[string]held{"before": before, "after": after} {
		if got := h.request.Answer(t); got.Status != http.StatusOK || got.Body != "served" {
			t.Errorf("the request from %s the replacement was answered %+v", name, got)
		}
		h.request.End()
		if got, err := h.api.Recv(); err != nil || string(got.GetBody()) != traffictest.Answered {
			t.Errorf("the API call from %s the replacement was answered %v, %v", name, got, err)
		}
	}
	traffictest.Echoed(t, pod, "after")
	_ = pod.Close()
	select {
	case <-host.Program.Ended:
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the replaced program still runs after everything it held ended")
	}
}

func TestAnAgentThatRestartsCutsNothingAndWhatItDoesNotKnowYetHolds(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	const id = "container"
	handler, _, asked := front(false)
	traffictest.ServeSocket(t, h.dir(id), traffic.HTTPSocket, handler)
	program := traffictest.Start(t, h.config, os.Stderr)
	program.Tell(t, admitting(id, true))
	open := h.edge.Assign(t, post(id, true))
	defer open.End()
	if first := open.Next(t); first.GetAdmitted() == nil {
		t.Fatalf("the held request was answered %v", first)
	}

	traffictest.Attach(t, program.Control).Tell(t, running(id))
	open.SendBody(t, make([]byte, postedBytes))
	if got := open.Answer(t); got.Status != http.StatusOK {
		t.Fatalf("the request open across the restart was answered %+v", got)
	}
	next := h.edge.Assign(t, post(id, true))
	defer next.End()
	if first := next.Next(t); first.GetAdmitted() == nil || asked.Load() != 2 {
		t.Fatalf("a held request after the restart was answered %v and the supervisor asked %d times; want it to admit both", first, asked.Load())
	}
}

func TestAProgramTakesNoRequestBeforeItKnowsWhatRuns(t *testing.T) {
	t.Parallel()
	h := newHost(t)
	const id = "container"
	traffictest.ServeSocket(t, h.dir(id), traffic.HTTPSocket, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	traffictest.Start(t, h.config, os.Stderr).Tell(t, running(id))
	next := traffictest.Start(t, h.config, os.Stderr)
	for sent := range 100 {
		if got := h.edge.Send(t, get(id), ""); got.Status != http.StatusOK {
			t.Fatalf("request %d beside a program that was told nothing yet was answered %+v", sent, got)
		}
	}
	next.Tell(t, running(id))
	next.Await(t, "it takes requests", (*hostproto.TrafficReport).GetListening)
}

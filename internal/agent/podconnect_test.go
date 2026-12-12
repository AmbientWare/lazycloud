package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type podHost struct {
	data      *dataServer
	agent     *Agent
	container *container
	port      uint16
	signer    ed25519.PrivateKey
	workspace uuid.UUID
}

func echoListener(t *testing.T, network, address string) (string, *atomic.Int32) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	accepted := &atomic.Int32{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				_, _ = io.Copy(conn, conn)
				_ = conn.Close()
			}()
		}
	}()
	return listener.Addr().String(), accepted
}

func newPodHost(t *testing.T) *podHost {
	t.Helper()
	data, c := forwardingAgent(t, nil, os.Stderr)
	app, _ := echoListener(t, "tcp", "127.0.0.1:0")
	port := netip.MustParseAddrPort(app).Port()
	serveSocket(t, c, controlSocketName, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ports/"+strconv.Itoa(int(port)) || r.Header.Get("Upgrade") != supervisor.TunnelProtocol {
			http.Error(w, "connection refused", http.StatusBadGateway)
			return
		}
		tunnelTo(t, w, r, app)
	}))
	listener, err := c.a.pods.listen(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.a.goOwned(func(ctx context.Context) { c.a.pods.serve(ctx, listener) })
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.a.pods.update(&hostproto.InternalNetworks{TicketKey: public})
	return &podHost{data: data, agent: c.a, container: c, port: port, signer: signer, workspace: uuid.New()}
}

func (h *podHost) route() *hostproto.PodRoute {
	p := h.agent.pods
	return &hostproto.PodRoute{
		ContainerId: h.container.id, Address: p.advertised(), Certificate: p.certificate.Certificate[0],
		Ticket: h.ticket(h.signer, h.workspace, time.Now().Add(time.Minute)),
	}
}

func (h *podHost) ticket(key ed25519.PrivateKey, workspace uuid.UUID, expires time.Time) []byte {
	return hostproto.SignPodTicket(key, uuid.MustParse(h.container.id), workspace, h.port, expires)
}

func (h *podHost) present(t *testing.T, ticket []byte) (byte, net.Conn) {
	t.Helper()
	dialer := &tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}
	conn, err := dialer.DialContext(t.Context(), "tcp", h.agent.pods.advertised())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(testkit.WaitLimit))
	answer := make([]byte, 1)
	if _, err := conn.Write(ticket); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, answer); err != nil {
		t.Fatalf("the pod's host closed without answering the ticket: %v", err)
	}
	return answer[0], conn
}

type podServer struct {
	route    atomic.Pointer[hostproto.PodRoute]
	pod      *podHost
	asked    chan *hostproto.PodConnect
	relays   atomic.Int32
	finished chan struct{}
}

func newPodServer(pod *podHost, route *hostproto.PodRoute) *podServer {
	s := &podServer{pod: pod, asked: make(chan *hostproto.PodConnect, 64), finished: make(chan struct{}, 64)}
	s.route.Store(route)
	return s
}

func (d *dataServer) ConnectPod(stream hostproto.HostData_ConnectPodServer) error {
	s := d.pods.Load()
	if s == nil {
		return status.Error(codes.NotFound, "no pod of the workspace takes connections on that port")
	}
	defer func() { s.finished <- struct{}{} }()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	s.asked <- first.GetConnect()
	route := s.route.Load()
	if route == nil {
		return status.Error(codes.NotFound, "no pod of the workspace takes connections on that port")
	}
	if err := stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_Route{Route: route}}); err != nil {
		return err
	}
	if msg, err := stream.Recv(); err != nil || msg.GetRelay() == nil {
		return nil
	}
	s.relays.Add(1)
	var call *forwardCall
	for call == nil {
		select {
		case call = <-s.pod.data.calls:
		case <-stream.Context().Done():
			return nil
		}
		head := controlHead(s.pod.container.id, http.MethodGet, "/ports/"+strconv.Itoa(int(s.pod.port)))
		head.GetControl().Headers = []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: supervisor.TunnelProtocol}}
		if call.stream.Context().Err() != nil || call.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Head{Head: head}}) != nil {
			close(call.done)
			call = nil
		}
	}
	defer close(call.done)
	if first, err := call.stream.Recv(); err != nil || first.GetHead().GetStatus() != http.StatusSwitchingProtocols {
		return status.Errorf(codes.Unavailable, "the pod's host answered %v, %v", first, err)
	}
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				return
			}
			down := &hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: msg.GetData()}}
			if msg.GetEnd() != nil {
				down = &hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}
			}
			if call.stream.Send(down) != nil {
				return
			}
		}
	}()
	for {
		msg, err := call.stream.Recv()
		if err != nil {
			return nil
		}
		if msg.GetEnd() != nil {
			return stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_End{End: &hostproto.End{}}})
		}
		if err := stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_Data{Data: msg.GetData()}}); err != nil {
			return nil
		}
	}
}

func echoed(t *testing.T, conn net.Conn, message string) {
	t.Helper()
	if _, err := conn.Write([]byte(message)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != message {
		t.Fatalf("the pod sent back %q, %v; want %q", got, err, message)
	}
}

func TestAPodTicketAdmitsOneConnectionToTheContainerAndPortItNames(t *testing.T) {
	t.Parallel()
	pod := newPodHost(t)
	soon := time.Now().Add(time.Minute)
	used := pod.ticket(pod.signer, pod.workspace, soon)
	answer, conn := pod.present(t, used)
	if answer != podAdmitted {
		t.Fatalf("a fresh ticket was answered %d", answer)
	}
	echoed(t, conn, "ping")
	altered := func(offset int) []byte {
		ticket := pod.ticket(pod.signer, pod.workspace, soon)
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
		"a ticket another key signed":                pod.ticket(other, pod.workspace, soon),
		"a ticket past the clock skew allowed":       pod.ticket(pod.signer, pod.workspace, time.Now().Add(-2*hostproto.PodTicketSkew)),
		"a ticket for a container the host lacks":    hostproto.SignPodTicket(pod.signer, uuid.New(), pod.workspace, pod.port, soon),
	} {
		if answer, _ := pod.present(t, ticket); answer != podRefused {
			t.Errorf("%s was answered %d; want it refused", name, answer)
		}
	}
	if answer, _ := pod.present(t, pod.ticket(pod.signer, pod.workspace, time.Now().Add(-time.Second))); answer != podAdmitted {
		t.Error("a ticket was refused on a host whose clock runs a second ahead of the server's")
	}
}

func TestAWorkspaceAtItsShareOfAHostsPodConnectionsLeavesRoomForOthers(t *testing.T) {
	t.Parallel()
	pod := newPodHost(t)
	fresh := func(workspace uuid.UUID) []byte {
		return pod.ticket(pod.signer, workspace, time.Now().Add(time.Minute))
	}
	var held []net.Conn
	for range maxWorkspacePodConnections {
		answer, conn := pod.present(t, fresh(pod.workspace))
		if answer != podAdmitted {
			t.Fatalf("connection %d of the workspace was answered %d", len(held)+1, answer)
		}
		held = append(held, conn)
	}
	if answer, _ := pod.present(t, fresh(pod.workspace)); answer != podBusy {
		t.Fatalf("a workspace past its share was answered %d; want busy, which its dialer does not relay", answer)
	}
	answer, conn := pod.present(t, fresh(uuid.New()))
	if answer != podAdmitted {
		t.Fatalf("another workspace was answered %d while one held its whole share", answer)
	}
	echoed(t, conn, "ping")
	_ = held[0].Close()
	testkit.Eventually(t, "the workspace is admitted again after one of its connections ends", func() bool {
		answer, _ := pod.present(t, fresh(pod.workspace))
		return answer == podAdmitted
	})
}

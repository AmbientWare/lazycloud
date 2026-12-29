package traffictest

import (
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/supervisor"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

func podCertificate(t testing.TB) (certificate, key []byte) {
	t.Helper()
	certificate, private := testkit.Certificate(t, &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{traffic.PodPeerName},
	}, nil, nil)
	key, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key
}

// PodHost is a host with one pod, a container whose Port echoes.
type PodHost struct {
	Edge      *Edge
	Container string
	Port      uint16
	Workspace uuid.UUID
	Signer    ed25519.PrivateKey
	// Config is its program's.
	Config  traffic.Config
	Program *Program
	key     ed25519.PublicKey
}

// NewPodHost runs a host. register adds to what its server serves.
func NewPodHost(t testing.TB, register ...func(grpc.ServiceRegistrar)) *PodHost {
	t.Helper()
	app, _ := EchoListener(t, "tcp", "127.0.0.1:0")
	h := &PodHost{Edge: NewEdge(), Container: uuid.NewString(), Port: netip.MustParseAddrPort(app).Port(), Workspace: uuid.New()}
	listener := testkit.Listen(t)
	server := grpc.NewServer()
	for _, add := range append(register, h.Edge.Register) {
		add(server)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	h.Config = Config(t, listener.Addr().String())
	ServeSocket(t, filepath.Join(h.Config.SocketDir, h.Container), traffic.ControlSocket, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ports/"+strconv.Itoa(int(h.Port)) || r.Header.Get("Upgrade") != supervisor.TunnelProtocol {
			http.Error(w, "connection refused", http.StatusBadGateway)
			return
		}
		TunnelTo(t, w, r, app)
	}))
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Signer, h.key = signer, public
	h.Program = Start(t, h.Config, os.Stderr)
	h.Program.Tell(t, h.State())
	h.Config.PodAddress = h.Program.Await(t, "it takes other hosts' connections", func(r *hostproto.TrafficReport) bool { return r.GetPodAddress() != "" }).GetPodAddress()
	return h
}

// State is what the host's agent tells the program.
func (h *PodHost) State() *hostproto.TrafficState {
	return &hostproto.TrafficState{
		Containers: []*hostproto.TrafficContainer{{ContainerId: h.Container}},
		Networks:   &hostproto.InternalNetworks{TicketKey: h.key},
	}
}

// Route is what the server answers a container that connects to the pod.
func (h *PodHost) Route() *hostproto.PodRoute {
	return &hostproto.PodRoute{
		ContainerId: h.Container, Address: h.Config.PodAddress, Certificate: h.Config.Certificate,
		Ticket: h.Ticket(h.Signer, h.Workspace, time.Now().Add(time.Minute)),
	}
}

// Ticket admits one connection to the pod, signed with key.
func (h *PodHost) Ticket(key ed25519.PrivateKey, workspace uuid.UUID, expires time.Time) []byte {
	return hostproto.SignPodTicket(key, uuid.MustParse(h.Container), workspace, h.Port, expires)
}

// Present presents ticket on a connection to the host and returns its answer
// and the connection, which closes with the test.
func (h *PodHost) Present(t testing.TB, ticket []byte) (byte, net.Conn) {
	t.Helper()
	answer, conn, err := h.TryPresent(t, ticket)
	if err != nil {
		t.Fatalf("the pod's host closed without answering the ticket: %v", err)
	}
	return answer, conn
}

// TryPresent is Present for a host that may close the connection unanswered,
// as one whose program is being replaced can.
func (h *PodHost) TryPresent(t testing.TB, ticket []byte) (byte, net.Conn, error) {
	t.Helper()
	dialer := &tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}
	conn, err := dialer.DialContext(t.Context(), "tcp", h.Config.PodAddress)
	if err != nil {
		return 0, nil, fmt.Errorf("connect to the pod's host: %w", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(testkit.WaitLimit))
	answer := make([]byte, 1)
	if _, err := conn.Write(ticket); err != nil {
		return 0, nil, fmt.Errorf("send the ticket: %w", err)
	}
	if _, err := io.ReadFull(conn, answer); err != nil {
		return 0, nil, fmt.Errorf("read the answer to the ticket: %w", err)
	}
	return answer[0], conn, nil
}

// Fill presents tickets of the host's workspace until it holds its share and
// returns the connections.
func (h *PodHost) Fill(t testing.TB) []net.Conn {
	t.Helper()
	var held []net.Conn
	for {
		answer, conn := h.Present(t, h.Ticket(h.Signer, h.Workspace, time.Now().Add(time.Minute)))
		switch {
		case answer == traffic.PodAdmitted:
			held = append(held, conn)
		case answer == traffic.PodBusy && len(held) > 0:
			return held
		default:
			t.Fatalf("the pod's host answered %d with %d connections of the workspace open", answer, len(held))
		}
	}
}

// Pods is how an edge answers the pod connections containers open.
type Pods struct {
	// Asked is every connection a container asked for.
	Asked chan *hostproto.PodConnect
	// Finished receives once for each call that ended.
	Finished chan struct{}
	// Relays counts the connections the edge carried itself.
	Relays atomic.Int32
	host   *PodHost
	route  *hostproto.PodRoute
}

// NewPods answers every connection with route and relays to host, or finds
// no pod when route is nil.
func NewPods(host *PodHost, route *hostproto.PodRoute) *Pods {
	return &Pods{host: host, route: route, Asked: make(chan *hostproto.PodConnect, 64), Finished: make(chan struct{}, 64)}
}

func (d *hostData) ConnectPod(stream hostproto.HostData_ConnectPodServer) error {
	s := d.edge.pods.Load()
	if s == nil {
		return status.Error(codes.NotFound, "no pod of the workspace takes connections on that port")
	}
	defer func() { s.Finished <- struct{}{} }()
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	s.Asked <- first.GetConnect()
	if s.route == nil {
		return status.Error(codes.NotFound, "no pod of the workspace takes connections on that port")
	}
	if err := stream.Send(&hostproto.PodConnectDown{Body: &hostproto.PodConnectDown_Route{Route: s.route}}); err != nil {
		return err
	}
	if msg, err := stream.Recv(); err != nil || msg.GetRelay() == nil {
		return nil
	}
	s.Relays.Add(1)
	return s.relay(stream)
}

func (s *Pods) relay(stream hostproto.HostData_ConnectPodServer) error {
	head := Control(s.host.Container, http.MethodGet, "/ports/"+strconv.Itoa(int(s.host.Port)), Upgrade(supervisor.TunnelProtocol)...)
	var call *Call
	for given := false; !given; {
		select {
		case call = <-s.host.Edge.calls:
			given = call.give(head)
		case <-stream.Context().Done():
			return nil
		}
	}
	defer call.End()
	if first, err := call.Stream.Recv(); err != nil || first.GetHead().GetStatus() != http.StatusSwitchingProtocols {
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
			if call.Stream.Send(down) != nil {
				return
			}
		}
	}()
	for {
		msg, err := call.Stream.Recv()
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

// EchoListener sends back what it is sent and counts the connections it took.
func EchoListener(t testing.TB, network, address string) (string, *atomic.Int32) {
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

// Echoed sends message on conn and has it come back.
func Echoed(t testing.TB, conn net.Conn, message string) {
	t.Helper()
	if _, err := conn.Write([]byte(message)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(conn, got); err != nil || string(got) != message {
		t.Fatalf("the pod sent back %q, %v; want %q", got, err, message)
	}
}

// TunnelTo answers r as a supervisor opens a tunnel, to address.
func TunnelTo(t testing.TB, w http.ResponseWriter, r *http.Request, address string) {
	t.Helper()
	upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", address)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + supervisor.TunnelProtocol + "\r\n\r\n")
	_ = buffered.Flush()
	go func() {
		_, _ = io.Copy(upstream, buffered)
		if half, ok := upstream.(*net.TCPConn); ok {
			_ = half.CloseWrite()
		}
	}()
	_, _ = io.Copy(conn, upstream)
	_ = conn.Close()
	_ = upstream.Close()
}

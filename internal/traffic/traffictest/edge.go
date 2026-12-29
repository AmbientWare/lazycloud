// Package traffictest stands in for what a host's traffic program talks to:
// the edge that gives it requests and pod connections, a pod's host and a
// store.
package traffictest

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type Edge struct {
	// EndListen ends a Listen for each value it is sent, as a server that
	// shuts down does.
	EndListen chan struct{}
	calls     chan *Call
	pods      atomic.Pointer[Pods]

	mu      sync.Mutex
	listens map[string]chan struct{}
}

func NewEdge() *Edge {
	return &Edge{EndListen: make(chan struct{}), calls: make(chan *Call, 64), listens: map[string]chan struct{}{}}
}

func (e *Edge) Register(server grpc.ServiceRegistrar) {
	hostproto.RegisterHostDataServer(server, &hostData{edge: e})
}

func (e *Edge) Listens() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Sorted(maps.Keys(e.listens))
}

func (e *Edge) ServePods(pods *Pods) { e.pods.Store(pods) }

type hostData struct {
	hostproto.UnimplementedHostDataServer
	edge *Edge
}

func (d *hostData) Listen(r *hostproto.ListenRequest, stream hostproto.HostData_ListenServer) error {
	ended := make(chan struct{})
	d.edge.mu.Lock()
	d.edge.listens[r.GetId()] = ended
	d.edge.mu.Unlock()
	defer func() {
		d.edge.mu.Lock()
		delete(d.edge.listens, r.GetId())
		d.edge.mu.Unlock()
		close(ended)
	}()
	if err := stream.SendHeader(nil); err != nil {
		return fmt.Errorf("confirm the Listen: %w", err)
	}
	select {
	case <-stream.Context().Done():
		return nil
	case <-d.edge.EndListen:
		return status.Error(codes.Unavailable, "the server is shutting down")
	}
}

func (d *hostData) Forward(stream hostproto.HostData_ForwardServer) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	d.edge.mu.Lock()
	listen := d.edge.listens[strings.Join(md.Get(hostproto.ListenMetadata), "")]
	d.edge.mu.Unlock()
	if listen == nil {
		return nil
	}
	call := &Call{Stream: stream, listen: listen, assigned: make(chan struct{}), done: make(chan struct{})}
	select {
	case d.edge.calls <- call:
	case <-listen:
		return nil
	case <-stream.Context().Done():
		return nil
	}
	select {
	case <-call.assigned:
	case <-listen:
		if call.take() {
			return nil
		}
	case <-stream.Context().Done():
		return nil
	}
	select {
	case <-call.done:
	case <-stream.Context().Done():
	}
	return nil
}

type Call struct {
	Stream   hostproto.HostData_ForwardServer
	listen   chan struct{}
	taken    atomic.Bool
	assigned chan struct{}
	done     chan struct{}
}

func (c *Call) take() bool { return c.taken.CompareAndSwap(false, true) }

func (c *Call) give(head *hostproto.RequestHead) bool {
	if !c.take() {
		return false
	}
	close(c.assigned)
	if c.Stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Head{Head: head}}) != nil {
		c.End()
		return false
	}
	return true
}

func (c *Call) End() { close(c.done) }

type Answer struct {
	Status int32
	Body   string
	Err    *hostproto.ForwardError
}

func (e *Edge) Send(t testing.TB, head *hostproto.RequestHead, body string) Answer {
	t.Helper()
	call := e.Assign(t, head)
	defer call.End()
	call.SendBody(t, []byte(body))
	return call.Answer(t)
}

func (e *Edge) Assign(t testing.TB, head *hostproto.RequestHead) *Call {
	t.Helper()
	deadline := time.After(testkit.WaitLimit)
	for {
		select {
		case call := <-e.calls:
			if call.give(head) {
				return call
			}
		case <-deadline:
			t.Fatal("the host opened no stream for a request")
			return nil
		}
	}
}

// Tunnel assigns a request that upgrades its connection and returns once it
// has. The call ends with the test.
func (e *Edge) Tunnel(t testing.TB, head *hostproto.RequestHead) *Call {
	t.Helper()
	call := e.Assign(t, head)
	t.Cleanup(call.End)
	if m := call.Next(t); m.GetHead().GetStatus() != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade answered %v", m)
	}
	return call
}

func (c *Call) SendBody(t testing.TB, body []byte) {
	t.Helper()
	for len(body) > 0 {
		n := min(hostproto.ForwardChunk, len(body))
		if err := c.Stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: body[:n]}}); err != nil {
			t.Fatal(err)
		}
		body = body[n:]
	}
	if err := c.Stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}}); err != nil {
		t.Fatal(err)
	}
}

func (c *Call) Next(t testing.TB) *hostproto.ForwardUp {
	t.Helper()
	type received struct {
		message *hostproto.ForwardUp
		err     error
	}
	got := make(chan received, 1)
	go func() {
		m, err := c.Stream.Recv()
		got <- received{m, err}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("receive from the host: %v", r.err)
		}
		return r.message
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the host sent nothing")
		return nil
	}
}

func (c *Call) Answer(t testing.TB) Answer {
	t.Helper()
	var answer Answer
	for {
		switch body := c.Next(t).GetBody().(type) {
		case *hostproto.ForwardUp_Head:
			answer.Status = body.Head.GetStatus()
		case *hostproto.ForwardUp_Data:
			answer.Body += string(body.Data)
		case *hostproto.ForwardUp_Error:
			answer.Err = body.Error
			return answer
		case *hostproto.ForwardUp_End:
			return answer
		}
	}
}

func Control(container, method, uri string, headers ...*hostproto.Header) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Kind: &hostproto.RequestHead_Control{Control: &hostproto.HttpRequest{
		Method: method, Uri: uri, Host: "container", Headers: headers,
	}}}
}

// HTTP is the head of a request to a container's own HTTP server.
func HTTP(container, method, uri string, headers ...*hostproto.Header) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Kind: &hostproto.RequestHead_Http{Http: &hostproto.HttpRequest{
		Method: method, Uri: uri, Host: "app.example", Headers: headers,
	}}}
}

func Port(container string, port int32, uri string, headers ...*hostproto.Header) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Kind: &hostproto.RequestHead_Port{Port: &hostproto.PortRequest{
		Port: port, Http: &hostproto.HttpRequest{Method: http.MethodGet, Uri: uri, Host: "pod.example", Headers: headers},
	}}}
}

func Upgrade(protocol string) []*hostproto.Header {
	return []*hostproto.Header{{Name: "Connection", Value: "Upgrade"}, {Name: "Upgrade", Value: protocol}}
}

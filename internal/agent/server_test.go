package agent

import (
	"context"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type hostServer struct {
	hostproto.UnimplementedHostServiceServer
	joinToken, hostID, hostToken string

	sessions    chan *serverSession
	enrolls     chan *hostproto.EnrollRequest
	completions chan *hostproto.CompleteTaskRequest
	builds      chan *hostproto.CompleteImageBuildRequest
	snapshots   chan *hostproto.CompleteSnapshotRequest
	filesystems chan *hostproto.CompleteFilesystemImageRequest
	data        *dataServer

	mu                 sync.Mutex
	queued             map[string][]*hostproto.ClaimedTask
	changed            chan struct{}
	logs               []*hostproto.LogLine
	containerLogs      map[string][]string
	buildLogs          []string
	appendGate         chan struct{}
	held               map[string]*os.File
	releases           *releases
	completeOutage     bool
	refusedCompletions int
	answerBuild        func(*hostproto.CompleteImageBuildRequest) *hostproto.CompleteImageBuildResponse
	answerPlatform     func(named []string) []*hostproto.PlatformImage
}

type serverSession struct {
	hello  *hostproto.Hello
	stream hostproto.HostService_SessionServer
	msgs   chan *hostproto.HostMessage
	end    chan struct{}
	exits  map[string]*hostproto.ContainerExit
}

func newHostServer() *hostServer {
	return &hostServer{
		joinToken: "lc_join", hostID: uuid.NewString(), hostToken: "lc_host_" + uuid.NewString(),
		sessions:      make(chan *serverSession, 8),
		enrolls:       make(chan *hostproto.EnrollRequest, 8),
		completions:   make(chan *hostproto.CompleteTaskRequest, 64),
		builds:        make(chan *hostproto.CompleteImageBuildRequest, 8),
		snapshots:     make(chan *hostproto.CompleteSnapshotRequest, 8),
		filesystems:   make(chan *hostproto.CompleteFilesystemImageRequest, 8),
		data:          &dataServer{calls: make(chan *forwardCall, 64)},
		queued:        map[string][]*hostproto.ClaimedTask{},
		containerLogs: map[string][]string{},
		held:          map[string]*os.File{},
		changed:       make(chan struct{}),
	}
}

func (s *hostServer) authorize(ctx context.Context, method string) error {
	if method == hostproto.HostService_Enroll_FullMethodName {
		return nil
	}
	md, _ := metadata.FromIncomingContext(ctx)
	s.mu.Lock()
	token := s.hostToken
	s.mu.Unlock()
	if got := md.Get("authorization"); len(got) != 1 || got[0] != "Bearer "+token {
		return status.Error(codes.Unauthenticated, "bad host token")
	}
	return nil
}

// serve keeps every socket it opens until the test ends, so serving an
// address again after a Stop takes the same socket, not a port another
// process may have bound meanwhile.
func (s *hostServer) serve(t *testing.T, address string) (*grpc.Server, string) {
	t.Helper()
	listener := s.listen(t, address)
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxMessageBytes),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			if err := s.authorize(ctx, info.FullMethod); err != nil {
				return nil, err
			}
			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			if err := s.authorize(ss.Context(), info.FullMethod); err != nil {
				return err
			}
			return handler(srv, ss)
		}),
	)
	hostproto.RegisterHostServiceServer(server, s)
	hostproto.RegisterHostDataServer(server, s.data)
	go func() { _ = server.Serve(listener) }()
	return server, listener.Addr().String()
}

func (s *hostServer) listen(t *testing.T, address string) net.Listener {
	t.Helper()
	s.mu.Lock()
	held := s.held[address]
	s.mu.Unlock()
	if held != nil {
		listener, err := net.FileListener(held)
		if err != nil {
			t.Fatal(err)
		}
		return listener
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	held, err = listener.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Close() })
	s.mu.Lock()
	s.held[listener.Addr().String()] = held
	s.mu.Unlock()
	return listener
}

func (s *hostServer) Enroll(_ context.Context, r *hostproto.EnrollRequest) (*hostproto.EnrollResponse, error) {
	s.enrolls <- r
	if r.GetJoinToken() != s.joinToken && r.GetCloudIdentity() == nil {
		return nil, status.Error(codes.PermissionDenied, "bad join token")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return &hostproto.EnrollResponse{HostId: s.hostID, HostToken: s.hostToken}, nil
}

func (s *hostServer) revoke() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hostToken = "lc_host_" + uuid.NewString()
}

func (s *hostServer) Session(stream hostproto.HostService_SessionServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	session := &serverSession{hello: first.GetHello(), stream: stream, msgs: make(chan *hostproto.HostMessage, 1024), end: make(chan struct{}), exits: map[string]*hostproto.ContainerExit{}}
	s.mu.Lock()
	answer := s.answerPlatform
	s.mu.Unlock()
	var platform []*hostproto.PlatformImage
	if answer != nil {
		platform = answer(session.hello.GetPlatformImages())
	}
	if len(platform) > 0 {
		if err := stream.Send(&hostproto.ServerMessage{CommandId: uuid.NewString(), Body: &hostproto.ServerMessage_PlatformImages{
			PlatformImages: &hostproto.PlatformImages{Images: platform},
		}}); err != nil {
			return err
		}
	}
	s.sessions <- session
	received := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				close(session.msgs)
				received <- err
				return
			}
			session.msgs <- m
		}
	}()
	select {
	case err := <-received:
		return err
	case <-session.end:
		return status.Error(codes.Unavailable, "the test ended the session")
	}
}

func (s *hostServer) enqueue(container string, task *hostproto.ClaimedTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued[container] = append(s.queued[container], task)
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *hostServer) ClaimTasks(ctx context.Context, r *hostproto.ClaimTasksRequest) (*hostproto.ClaimTasksResponse, error) {
	deadline := time.After(time.Duration(r.GetWaitSeconds()) * time.Second)
	for {
		s.mu.Lock()
		queue := s.queued[r.GetContainerId()]
		n := min(len(queue), int(r.GetMaxTasks()))
		if n > 0 {
			s.queued[r.GetContainerId()] = queue[n:]
			s.mu.Unlock()
			return &hostproto.ClaimTasksResponse{Tasks: queue[:n]}, nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-deadline:
			return &hostproto.ClaimTasksResponse{}, nil
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
}

func (s *hostServer) CompleteTask(_ context.Context, r *hostproto.CompleteTaskRequest) (*hostproto.CompleteTaskResponse, error) {
	s.mu.Lock()
	outage := s.completeOutage
	if outage {
		s.refusedCompletions++
	}
	s.mu.Unlock()
	if outage {
		return nil, status.Error(codes.Unavailable, "server is restarting")
	}
	s.completions <- r
	return &hostproto.CompleteTaskResponse{}, nil
}

// gateLogs makes every AppendLogs call wait until the returned channel is
// closed or fed.
func (s *hostServer) gateLogs() chan struct{} {
	gate := make(chan struct{})
	s.mu.Lock()
	s.appendGate = gate
	s.mu.Unlock()
	return gate
}

func (s *hostServer) AppendLogs(ctx context.Context, r *hostproto.AppendLogsRequest) (*hostproto.AppendLogsResponse, error) {
	s.mu.Lock()
	gate := s.appendGate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, r.GetLines()...)
	for _, line := range r.GetLines() {
		s.containerLogs[r.GetContainerId()] = append(s.containerLogs[r.GetContainerId()], line.GetData())
	}
	return &hostproto.AppendLogsResponse{}, nil
}

func (s *hostServer) output(attempt string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, line := range s.logs {
		if line.GetAttemptId() == attempt {
			b.WriteString(line.GetData() + "\n")
		}
	}
	return b.String()
}

func (s *serverSession) send(t *testing.T, m *hostproto.ServerMessage) {
	t.Helper()
	if err := s.stream.Send(m); err != nil {
		t.Fatal(err)
	}
}

// record keeps what a later wait needs from a message taken off msgs: a
// container's exit is reported once.
func (s *serverSession) record(m *hostproto.HostMessage) {
	if r := m.GetContainer(); r.GetPhase() == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		s.exits[r.GetContainerId()] = r.GetExit()
	}
}

func (s *serverSession) until(t *testing.T, match func(*hostproto.HostMessage) bool) *hostproto.HostMessage {
	t.Helper()
	deadline := time.After(testkit.WaitLimit)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				t.Fatal("session closed")
			}
			s.record(m)
			if match(m) {
				return m
			}
		case <-deadline:
			t.Fatal("timed out waiting for a host message")
			return nil
		}
	}
}

type dataServer struct {
	hostproto.UnimplementedHostDataServer
	calls chan *forwardCall
}

type forwardCall struct {
	stream hostproto.HostData_ForwardServer
	done   chan struct{}
}

func (d *dataServer) Listen(_ *hostproto.ListenRequest, stream hostproto.HostData_ListenServer) error {
	<-stream.Context().Done()
	return nil
}

func (d *dataServer) Forward(stream hostproto.HostData_ForwardServer) error {
	call := &forwardCall{stream: stream, done: make(chan struct{})}
	select {
	case d.calls <- call:
	case <-stream.Context().Done():
		return nil
	}
	select {
	case <-call.done:
	case <-stream.Context().Done():
	}
	return nil
}

type forwarded struct {
	status int32
	body   string
	err    *hostproto.ForwardError
}

func (d *dataServer) forward(t *testing.T, head *hostproto.RequestHead, body string) forwarded {
	t.Helper()
	call := d.assign(t, head)
	defer close(call.done)
	send := func(m *hostproto.ForwardDown) {
		if err := call.stream.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	if body != "" {
		send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Data{Data: []byte(body)}})
	}
	send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_End{End: &hostproto.End{}}})
	var out forwarded
	var b strings.Builder
	for {
		m, err := call.stream.Recv()
		if err != nil {
			t.Fatalf("receive response: %v", err)
		}
		switch body := m.GetBody().(type) {
		case *hostproto.ForwardUp_Head:
			out.status = body.Head.GetStatus()
		case *hostproto.ForwardUp_Data:
			b.Write(body.Data)
		case *hostproto.ForwardUp_Error:
			out.err = body.Error
			return out
		case *hostproto.ForwardUp_End:
			out.body = b.String()
			return out
		}
	}
}

func (d *dataServer) assign(t *testing.T, head *hostproto.RequestHead) *forwardCall {
	t.Helper()
	deadline := time.After(testkit.WaitLimit)
	for {
		select {
		case call := <-d.calls:
			if call.stream.Context().Err() == nil && call.stream.Send(&hostproto.ForwardDown{Body: &hostproto.ForwardDown_Head{Head: head}}) == nil {
				return call
			}
			close(call.done)
		case <-deadline:
			t.Fatal("the agent opened no data stream")
			return nil
		}
	}
}

func (d *dataServer) tunnel(t *testing.T, head *hostproto.RequestHead) *forwardCall {
	t.Helper()
	call := d.assign(t, head)
	t.Cleanup(func() { close(call.done) })
	m, err := call.stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if m.GetHead().GetStatus() != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade answered %v", m)
	}
	return call
}

func controlHead(container, method, uri string) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Kind: &hostproto.RequestHead_Control{Control: &hostproto.HttpRequest{Method: method, Uri: uri, Host: "container"}}}
}

func portHead(container string, port int32, uri string, headers ...*hostproto.Header) *hostproto.RequestHead {
	return &hostproto.RequestHead{ContainerId: container, Kind: &hostproto.RequestHead_Port{Port: &hostproto.PortRequest{
		Port: port, Http: &hostproto.HttpRequest{Method: http.MethodGet, Uri: uri, Host: "pod.example", Headers: headers},
	}}}
}

func (s *hostServer) CompleteSnapshot(_ context.Context, r *hostproto.CompleteSnapshotRequest) (*hostproto.CompleteSnapshotResponse, error) {
	s.snapshots <- r
	return &hostproto.CompleteSnapshotResponse{}, nil
}

func (s *hostServer) CompleteFilesystemImage(_ context.Context, r *hostproto.CompleteFilesystemImageRequest) (*hostproto.CompleteFilesystemImageResponse, error) {
	s.filesystems <- r
	return &hostproto.CompleteFilesystemImageResponse{}, nil
}

func (s *hostServer) containerLog(container string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.containerLogs[container], "\n")
}

func (s *hostServer) CompleteImageBuild(_ context.Context, r *hostproto.CompleteImageBuildRequest) (*hostproto.CompleteImageBuildResponse, error) {
	s.builds <- r
	s.mu.Lock()
	answer := s.answerBuild
	s.mu.Unlock()
	if answer != nil {
		return answer(r), nil
	}
	return &hostproto.CompleteImageBuildResponse{}, nil
}

func (s *hostServer) AppendImageBuildLogs(_ context.Context, r *hostproto.AppendImageBuildLogsRequest) (*hostproto.AppendImageBuildLogsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range r.GetLines() {
		s.buildLogs = append(s.buildLogs, line.GetData())
	}
	return &hostproto.AppendImageBuildLogsResponse{}, nil
}

func (s *hostServer) buildOutput() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.buildLogs, "\n")
}

type releases struct {
	mu       sync.Mutex
	failures int
	released []*hostproto.ReleaseDiskRequest
	reported []*hostproto.DiskFailure
}

func (r *releases) release(req *hostproto.ReleaseDiskRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failures > 0 {
		r.failures--
		return status.Error(codes.Unavailable, "release refused for the test")
	}
	r.released = append(r.released, req)
	return nil
}

func (r *releases) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.released)
}

func (r *releases) failuresReported() []*hostproto.DiskFailure {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*hostproto.DiskFailure(nil), r.reported...)
}

func (s *hostServer) RecordDiskFailure(_ context.Context, req *hostproto.RecordDiskFailureRequest) (*hostproto.RecordDiskFailureResponse, error) {
	s.releases.mu.Lock()
	defer s.releases.mu.Unlock()
	if req.GetFailure() != nil {
		s.releases.reported = append(s.releases.reported, req.GetFailure())
	}
	return &hostproto.RecordDiskFailureResponse{}, nil
}

func (r *releases) failuresLeft() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failures
}

func (s *hostServer) ReleaseDisk(_ context.Context, req *hostproto.ReleaseDiskRequest) (*hostproto.ReleaseDiskResponse, error) {
	if s.releases == nil {
		return nil, status.Error(codes.Unimplemented, "no disks in this test")
	}
	if err := s.releases.release(req); err != nil {
		return nil, err
	}
	return &hostproto.ReleaseDiskResponse{}, nil
}

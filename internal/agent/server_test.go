package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

type hostServer struct {
	hostproto.UnimplementedHostServiceServer
	joinToken, hostID string
	data              *dataServer
	view              *hostView

	mu             sync.Mutex
	hostToken      string
	queued         map[string][]*hostproto.ClaimedTask
	queueChanged   chan struct{}
	held           map[string]*os.File
	completeOutage bool
	takesReleases  bool
	refuseReleases int
	answerBuild    func(*hostproto.CompleteImageBuildRequest) *hostproto.CompleteImageBuildResponse
	answerPlatform func(named []string) []*hostproto.PlatformImage
	blockVolumes   map[string]blockGrant
	onNodeReport   func(*hostproto.DatabaseNodeReport)
}

func newHostServer() *hostServer {
	return &hostServer{
		joinToken: "lc_join", hostID: uuid.NewString(), hostToken: "lc_host_" + uuid.NewString(),
		data:         &dataServer{calls: make(chan *forwardCall, 64), endListen: make(chan struct{})},
		view:         newHostView(),
		queued:       map[string][]*hostproto.ClaimedTask{},
		queueChanged: make(chan struct{}),
		held:         map[string]*os.File{},
		blockVolumes: map[string]blockGrant{},
	}
}

type hostView struct {
	mu      sync.Mutex
	changed chan struct{}
	agent   *agentRun

	enrollments        []*hostproto.EnrollRequest
	sessions           []*serverSession
	unfinished         map[string]bool
	completions        map[string]*hostproto.CompleteTaskRequest
	repeated           []*hostproto.CompleteTaskRequest
	refusedCompletions int
	builds             map[string][]*hostproto.CompleteImageBuildRequest
	snapshots          map[string]*hostproto.CompleteSnapshotRequest
	filesystems        map[string]*hostproto.CompleteFilesystemImageRequest
	released           []*hostproto.ReleaseDiskRequest
	refusedReleases    int
	diskFailures       []*hostproto.DiskFailure
	blockMounted       []*hostproto.ReportBlockVolumeMountedRequest
	blockReleases      []blockRelease
	nodeReports        []*hostproto.DatabaseNodeReport
	logs               []*hostproto.LogLine
	containerLogs      map[string][]string
	buildLogs          []string
}

type agentRun struct {
	done chan struct{}
	err  error
}

func newHostView() *hostView {
	return &hostView{
		changed:       make(chan struct{}),
		unfinished:    map[string]bool{},
		completions:   map[string]*hostproto.CompleteTaskRequest{},
		builds:        map[string][]*hostproto.CompleteImageBuildRequest{},
		snapshots:     map[string]*hostproto.CompleteSnapshotRequest{},
		filesystems:   map[string]*hostproto.CompleteFilesystemImageRequest{},
		containerLogs: map[string][]string{},
	}
}

func (v *hostView) fold(record func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	record()
	close(v.changed)
	v.changed = make(chan struct{})
}

func (v *hostView) wake() {
	v.fold(func() {})
}

func (v *hostView) failWaitsWhenExited(a *agentRun) {
	v.fold(func() { v.agent = a })
}

func (v *hostView) await(t testing.TB, what string, ok func() bool) {
	t.Helper()
	v.wait(t, testkit.WaitLimit, nil, what, ok)
}

func (v *hostView) awaitBuild(t testing.TB, what string, ok func() bool) {
	t.Helper()
	v.wait(t, 5*time.Minute, nil, what, ok)
}

func (v *hostView) wait(t testing.TB, limit time.Duration, session *serverSession, what string, ok func() bool) {
	t.Helper()
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	for {
		v.mu.Lock()
		done := ok()
		changed, agent := v.changed, v.agent
		failure := ""
		if !done {
			failure = v.endedLocked(session)
		}
		if failure != "" {
			failure += " before " + what + "\n" + v.describeLocked()
		}
		v.mu.Unlock()
		if done {
			return
		}
		if failure != "" {
			t.Fatal(failure)
		}
		var exit <-chan struct{}
		if agent != nil && !agent.exited() {
			exit = agent.done
		}
		select {
		case <-changed:
		case <-exit:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s\n%s", what, v.describe())
		}
	}
}

func (a *agentRun) exited() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

func (v *hostView) endedLocked(session *serverSession) string {
	if session != nil && session.closed {
		return "the session ended"
	}
	if v.agent == nil || !v.agent.exited() || slices.ContainsFunc(v.sessions, func(s *serverSession) bool { return !s.closed }) {
		return ""
	}
	return fmt.Sprintf("the agent exited (%v)", v.agent.err)
}

func (v *hostView) describe() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.describeLocked()
}

func (v *hostView) describeLocked() string {
	var b strings.Builder
	fmt.Fprintf(&b, "the host told the server: %d enrollments, %d sessions, %d task outcomes (%d repeated, %d refused), %d build outcomes, %d snapshots, %d filesystems\n",
		len(v.enrollments), len(v.sessions), len(v.completions), len(v.repeated), v.refusedCompletions, len(v.builds), len(v.snapshots), len(v.filesystems))
	if v.agent != nil && v.agent.exited() {
		fmt.Fprintf(&b, "  the agent exited: %v\n", v.agent.err)
	}
	for n, s := range v.sessions {
		s.describeLocked(&b, n+1)
	}
	for attempt, claimed := range v.unfinished {
		state := "queued"
		if claimed {
			state = "claimed"
		}
		fmt.Fprintf(&b, "  attempt %s has no outcome (%s)\n", attempt, state)
	}
	return b.String()
}

type serverSession struct {
	hello *hostproto.Hello
	view  *hostView

	sending sync.Mutex
	stream  hostproto.HostService_SessionServer
	ended   chan struct{}
	endOnce sync.Once

	received   []*hostproto.HostMessage
	closed     bool
	containers map[string]*containerView
	unacked    map[string]string
	acks       map[string]bool
	reserve    map[string]*hostproto.ReserveReady
	traces     map[string]*hostproto.StartupTrace
}

type containerView struct {
	reports []*hostproto.ContainerReport
}

func (c *containerView) reached(phase hostproto.ContainerPhase) *hostproto.ContainerReport {
	if c == nil {
		return nil
	}
	for _, r := range c.reports {
		if r.GetPhase() == phase {
			return r
		}
	}
	return nil
}

func (c *containerView) latest() *hostproto.ContainerReport {
	if c == nil || len(c.reports) == 0 {
		return nil
	}
	return c.reports[len(c.reports)-1]
}

func (c *containerView) phases() []hostproto.ContainerPhase {
	var phases []hostproto.ContainerPhase
	if c == nil {
		return nil
	}
	for _, r := range c.reports {
		if len(phases) == 0 || phases[len(phases)-1] != r.GetPhase() {
			phases = append(phases, r.GetPhase())
		}
	}
	return phases
}

func newServerSession(view *hostView, hello *hostproto.Hello, stream hostproto.HostService_SessionServer) *serverSession {
	s := &serverSession{
		hello: hello, view: view, stream: stream, ended: make(chan struct{}),
		containers: map[string]*containerView{},
		unacked:    map[string]string{},
		acks:       map[string]bool{},
		reserve:    map[string]*hostproto.ReserveReady{},
		traces:     map[string]*hostproto.StartupTrace{},
	}
	for _, report := range hello.GetContainers() {
		s.report(report)
	}
	return s
}

func (s *serverSession) report(r *hostproto.ContainerReport) {
	c := s.containers[r.GetContainerId()]
	if c == nil {
		c = &containerView{}
		s.containers[r.GetContainerId()] = c
	}
	c.reports = append(c.reports, r)
}

func (s *serverSession) record(m *hostproto.HostMessage) {
	s.received = append(s.received, m)
	switch body := m.GetBody().(type) {
	case *hostproto.HostMessage_Container:
		s.report(body.Container)
	case *hostproto.HostMessage_Ack:
		s.acks[body.Ack.GetCommandId()] = true
		delete(s.unacked, body.Ack.GetCommandId())
	case *hostproto.HostMessage_ReserveReady:
		s.reserve[body.ReserveReady.GetAttemptId()] = body.ReserveReady
	case *hostproto.HostMessage_StartupTrace:
		s.traces[body.StartupTrace.GetContainerId()] = body.StartupTrace
	}
}

func messageKind(body any) string {
	kind := fmt.Sprintf("%T", body)
	return kind[strings.LastIndex(kind, "_")+1:]
}

func (s *serverSession) describeLocked(b *strings.Builder, n int) {
	state := "open"
	if s.closed {
		state = "ended"
	}
	kinds := map[string]int{}
	for _, m := range s.received {
		kinds[messageKind(m.GetBody())]++
	}
	fmt.Fprintf(b, "  session %d, %s: a Hello of %d containers, then %d messages %v\n", n, state, len(s.hello.GetContainers()), len(s.received), kinds)
	for id, c := range s.containers {
		fmt.Fprintf(b, "    container %s: %v", id, c.phases())
		if exit := c.reached(hostproto.ContainerPhase_CONTAINER_PHASE_EXITED).GetExit(); exit != nil {
			fmt.Fprintf(b, " (%v: %s)", exit.GetReason(), exit.GetMessage())
		}
		b.WriteString("\n")
	}
	for id, kind := range s.unacked {
		fmt.Fprintf(b, "    command %s (%s) has no ack\n", id, kind)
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
	s.view.fold(func() { s.view.enrollments = append(s.view.enrollments, r) })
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
	session := newServerSession(s.view, first.GetHello(), stream)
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
	s.view.fold(func() { s.view.sessions = append(s.view.sessions, session) })
	received := make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				s.view.fold(func() { session.closed = true })
				received <- err
				return
			}
			s.view.fold(func() { session.record(m) })
		}
	}()
	select {
	case err := <-received:
		return err
	case <-session.ended:
		return status.Error(codes.Unavailable, "the test ended the session")
	}
}

func (s *hostServer) enqueue(container string, task *hostproto.ClaimedTask) {
	s.view.fold(func() { s.view.unfinished[task.GetAttemptId()] = false })
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued[container] = append(s.queued[container], task)
	close(s.queueChanged)
	s.queueChanged = make(chan struct{})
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
			s.view.fold(func() {
				for _, task := range queue[:n] {
					s.view.unfinished[task.GetAttemptId()] = true
				}
			})
			return &hostproto.ClaimTasksResponse{Tasks: queue[:n]}, nil
		}
		changed := s.queueChanged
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

func (s *hostServer) refuseOutcomes(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.completeOutage = on
}

func (s *hostServer) CompleteTask(_ context.Context, r *hostproto.CompleteTaskRequest) (*hostproto.CompleteTaskResponse, error) {
	s.mu.Lock()
	outage := s.completeOutage
	s.mu.Unlock()
	if outage {
		s.view.fold(func() { s.view.refusedCompletions++ })
		return nil, status.Error(codes.Unavailable, "server is restarting")
	}
	s.view.fold(func() {
		if _, ok := s.view.completions[r.GetAttemptId()]; ok {
			s.view.repeated = append(s.view.repeated, r)
			return
		}
		s.view.completions[r.GetAttemptId()] = r
		delete(s.view.unfinished, r.GetAttemptId())
	})
	return &hostproto.CompleteTaskResponse{}, nil
}

func (s *hostServer) AppendLogs(ctx context.Context, r *hostproto.AppendLogsRequest) (*hostproto.AppendLogsResponse, error) {
	s.view.fold(func() {
		s.view.logs = append(s.view.logs, r.GetLines()...)
		for _, line := range r.GetLines() {
			s.view.containerLogs[r.GetContainerId()] = append(s.view.containerLogs[r.GetContainerId()], line.GetData())
		}
	})
	return &hostproto.AppendLogsResponse{}, nil
}

func (s *hostServer) output(attempt string) string {
	s.view.mu.Lock()
	defer s.view.mu.Unlock()
	var b strings.Builder
	for _, line := range s.view.logs {
		if line.GetAttemptId() == attempt {
			b.WriteString(line.GetData() + "\n")
		}
	}
	return b.String()
}

func (s *serverSession) send(t *testing.T, m *hostproto.ServerMessage) {
	t.Helper()
	s.view.fold(func() { s.unacked[m.GetCommandId()] = messageKind(m.GetBody()) })
	// gRPC allows one sender on a stream at a time.
	s.sending.Lock()
	defer s.sending.Unlock()
	if err := s.stream.Send(m); err != nil {
		t.Fatal(err)
	}
}

func (s *serverSession) end() {
	s.endOnce.Do(func() { close(s.ended) })
}

func (s *serverSession) await(t testing.TB, what string, ok func() bool) {
	t.Helper()
	s.view.wait(t, testkit.WaitLimit, s, what, ok)
}

func (s *serverSession) phase(t *testing.T, container string, phase hostproto.ContainerPhase) *hostproto.ContainerReport {
	t.Helper()
	var report, exit *hostproto.ContainerReport
	s.await(t, fmt.Sprintf("container %s in %v", container, phase), func() bool {
		report = s.containers[container].reached(phase)
		exit = s.containers[container].reached(hostproto.ContainerPhase_CONTAINER_PHASE_EXITED)
		return report != nil || exit != nil
	})
	if report == nil {
		t.Fatalf("container %s exited before %v: %v\n%s", container, phase, exit.GetExit(), s.view.describe())
	}
	return report
}

func (s *serverSession) phases(container string) []hostproto.ContainerPhase {
	s.view.mu.Lock()
	defer s.view.mu.Unlock()
	return s.containers[container].phases()
}

func (s *serverSession) acked(t *testing.T, command string) {
	t.Helper()
	s.await(t, "the ack of command "+command, func() bool { return s.acks[command] })
}

func awaited[T any](t testing.TB, await func(testing.TB, string, func() bool), what string, find func() *T) *T {
	t.Helper()
	var found *T
	await(t, what, func() bool {
		found = find()
		return found != nil
	})
	return found
}

func (s *serverSession) messages() []*hostproto.HostMessage {
	s.view.mu.Lock()
	defer s.view.mu.Unlock()
	return slices.Clone(s.received)
}

type dataServer struct {
	hostproto.UnimplementedHostDataServer
	calls     chan *forwardCall
	endListen chan struct{}
	pods      atomic.Pointer[podServer]
}

type forwardCall struct {
	stream hostproto.HostData_ForwardServer
	done   chan struct{}
}

func (d *dataServer) Listen(_ *hostproto.ListenRequest, stream hostproto.HostData_ListenServer) error {
	select {
	case <-stream.Context().Done():
		return nil
	case <-d.endListen:
		return status.Error(codes.Unavailable, "the server is shutting down")
	}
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
	return call.answer(t)
}

func (call *forwardCall) answer(t *testing.T) forwarded {
	t.Helper()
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
	s.view.fold(func() { s.view.snapshots[r.GetSnapshotId()] = r })
	return &hostproto.CompleteSnapshotResponse{}, nil
}

func (s *hostServer) CompleteFilesystemImage(_ context.Context, r *hostproto.CompleteFilesystemImageRequest) (*hostproto.CompleteFilesystemImageResponse, error) {
	s.view.fold(func() { s.view.filesystems[r.GetRequestId()] = r })
	return &hostproto.CompleteFilesystemImageResponse{}, nil
}

func (s *hostServer) containerLog(container string) string {
	s.view.mu.Lock()
	defer s.view.mu.Unlock()
	return strings.Join(s.view.containerLogs[container], "\n")
}

func (s *hostServer) CompleteImageBuild(_ context.Context, r *hostproto.CompleteImageBuildRequest) (*hostproto.CompleteImageBuildResponse, error) {
	s.view.fold(func() { s.view.builds[r.GetContainerId()] = append(s.view.builds[r.GetContainerId()], r) })
	s.mu.Lock()
	answer := s.answerBuild
	s.mu.Unlock()
	if answer != nil {
		return answer(r), nil
	}
	return &hostproto.CompleteImageBuildResponse{}, nil
}

func (s *hostServer) AppendImageBuildLogs(_ context.Context, r *hostproto.AppendImageBuildLogsRequest) (*hostproto.AppendImageBuildLogsResponse, error) {
	s.view.fold(func() {
		for _, line := range r.GetLines() {
			s.view.buildLogs = append(s.view.buildLogs, line.GetData())
		}
	})
	return &hostproto.AppendImageBuildLogsResponse{}, nil
}

func (s *hostServer) buildOutput() string {
	s.view.mu.Lock()
	defer s.view.mu.Unlock()
	return strings.Join(s.view.buildLogs, "\n")
}

func (s *hostServer) takeReleasesAfterRefusing(refuse int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.takesReleases, s.refuseReleases = true, refuse
}

func (s *hostServer) RecordDiskFailure(_ context.Context, req *hostproto.RecordDiskFailureRequest) (*hostproto.RecordDiskFailureResponse, error) {
	if req.GetFailure() != nil {
		s.view.fold(func() { s.view.diskFailures = append(s.view.diskFailures, req.GetFailure()) })
	}
	return &hostproto.RecordDiskFailureResponse{}, nil
}

func (s *hostServer) ReleaseDisk(_ context.Context, req *hostproto.ReleaseDiskRequest) (*hostproto.ReleaseDiskResponse, error) {
	s.mu.Lock()
	takes, refuse := s.takesReleases, s.refuseReleases > 0
	if refuse {
		s.refuseReleases--
	}
	s.mu.Unlock()
	if !takes {
		return nil, status.Error(codes.Unimplemented, "no disks in this test")
	}
	if refuse {
		s.view.fold(func() { s.view.refusedReleases++ })
		return nil, status.Error(codes.Unavailable, "release refused for the test")
	}
	s.view.fold(func() { s.view.released = append(s.view.released, req) })
	return &hostproto.ReleaseDiskResponse{}, nil
}

type blockGrant struct {
	grant  *hostproto.AcquireBlockVolumeResponse
	device string
}

type blockRelease struct {
	request      *hostproto.ReleaseBlockVolumeRequest
	mounted      bool
	exitReported bool
}

func (s *hostServer) grantBlockVolume(container string, grant blockGrant) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockVolumes[container] = grant
}

func (s *hostServer) blockGrant(container string) (blockGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant, ok := s.blockVolumes[container]
	if !ok {
		return blockGrant{}, status.Error(codes.NotFound, "no block volume for this container in this test")
	}
	return grant, nil
}

func (s *hostServer) databaseDirective() *hostproto.DatabaseNodeDirective {
	return &hostproto.DatabaseNodeDirective{Epoch: 1, Role: hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY, Secrets: &hostproto.DatabaseNodeSecrets{
		EnginePassword: testEnginePassword, ReplicationPassword: testReplicationPassword,
		Credentials: []*hostproto.DatabaseCredential{{Username: "postgres", Access: hostproto.DatabaseAccess_DATABASE_ACCESS_ADMIN, Verifier: testVerifier, Id: "test"}},
	}}
}

const (
	testEnginePassword      = "TESTENGINEPASSWORD"
	testReplicationPassword = "TESTREPLICATIONPASSWORD"
	testVerifier            = "TESTVERIFIER"
)

func (s *hostServer) DatabaseNode(ctx context.Context, r *hostproto.DatabaseNodeReport) (*hostproto.DatabaseNodeDirective, error) {
	s.mu.Lock()
	seen := s.onNodeReport
	s.mu.Unlock()
	if seen != nil {
		seen(r)
	}
	s.view.fold(func() { s.view.nodeReports = append(s.view.nodeReports, r) })
	if r.GetHeld().GetEpoch() == s.databaseDirective().GetEpoch() {
		<-ctx.Done()
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return s.databaseDirective(), nil
}

func (s *hostServer) AcquireBlockVolume(_ context.Context, r *hostproto.AcquireBlockVolumeRequest) (*hostproto.AcquireBlockVolumeResponse, error) {
	grant, err := s.blockGrant(r.GetContainerId())
	return grant.grant, err
}

func (s *hostServer) ReportBlockVolumeMounted(_ context.Context, r *hostproto.ReportBlockVolumeMountedRequest) (*hostproto.ReportBlockVolumeMountedResponse, error) {
	s.view.fold(func() { s.view.blockMounted = append(s.view.blockMounted, r) })
	return &hostproto.ReportBlockVolumeMountedResponse{}, nil
}

func (s *hostServer) ReleaseBlockVolume(_ context.Context, r *hostproto.ReleaseBlockVolumeRequest) (*hostproto.ReleaseBlockVolumeResponse, error) {
	grant, err := s.blockGrant(r.GetContainerId())
	if err != nil {
		return nil, err
	}
	mounted, err := deviceMounted(grant.device)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	s.view.fold(func() {
		exited := false
		for _, session := range s.view.sessions {
			exited = exited || session.containers[r.GetContainerId()].reached(hostproto.ContainerPhase_CONTAINER_PHASE_EXITED) != nil
		}
		s.view.blockReleases = append(s.view.blockReleases, blockRelease{request: r, mounted: mounted, exitReported: exited})
	})
	return &hostproto.ReleaseBlockVolumeResponse{}, nil
}

func deviceMounted(device string) (bool, error) {
	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_EXCL|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.EBUSY) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, unix.Close(fd)
}

func serveSource(t *testing.T, dir string, removed ...string) *hostproto.Source {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range removed {
		if _, err := w.CreateHeader(&zip.FileHeader{Name: name, Comment: removedComment}); err != nil {
			t.Fatal(err)
		}
	}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		name, _ := filepath.Rel(dir, path)
		header := &zip.FileHeader{Name: filepath.ToSlash(name)}
		header.SetMode(info.Mode())
		f, err := w.CreateHeader(header)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		return err
	})
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	archive := buf.Bytes()
	sum := sha256.Sum256(archive)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(archive)
	}))
	t.Cleanup(server.Close)
	return &hostproto.Source{Sha256: hex.EncodeToString(sum[:]), Url: server.URL + "/source.zip"}
}

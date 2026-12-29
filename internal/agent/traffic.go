package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/serverlink"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

const (
	trafficReportTimeout = 10 * time.Second
	trafficReapInterval  = 10 * time.Second
)

type trafficLink struct {
	a       *Agent
	dir     string
	config  traffic.Config
	pushing chan struct{}

	mu       sync.Mutex
	changes  chan struct{}
	version  int64
	programs map[*trafficProgram]struct{}
	current  *trafficProgram
	released bool
	retired  bool
	unreaped map[int]struct{}
}

type trafficProgram struct {
	socket string
	pid    int
	report *hostproto.TrafficReport
}

func newTrafficLink(a *Agent) *trafficLink {
	return &trafficLink{
		a: a, dir: filepath.Join(a.cfg.SocketDir, traffic.ControlDir),
		pushing:  make(chan struct{}),
		changes:  make(chan struct{}),
		programs: map[*trafficProgram]struct{}{},
		unreaped: map[int]struct{}{},
	}
}

func (c Config) server() serverlink.Server {
	return serverlink.Server{Address: c.Server, CA: c.ServerCA, Plaintext: c.ServerPlaintext}
}

func (t *trafficLink) configure(gateway netip.Addr, podAddress string, identity traffic.PodIdentity) error {
	t.config = traffic.Config{
		Server: t.a.cfg.server(), HostToken: t.a.identity.HostToken, SocketDir: t.a.cfg.SocketDir,
		Gateway: gateway, PodAddress: podAddress, PodIdentity: identity,
	}
	build, err := trafficBuild(t.a.cfg.TrafficPath, t.config)
	if err != nil {
		return err
	}
	t.config.Build = build
	return nil
}

func (t *trafficLink) open(ctx context.Context) error {
	if err := os.MkdirAll(t.dir, 0o700); err != nil {
		return fmt.Errorf("create the traffic program's directory: %w", err)
	}
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return fmt.Errorf("list traffic programs: %w", err)
	}
	for _, entry := range entries {
		socket := filepath.Join(t.dir, entry.Name())
		pid, err := traffic.Process(ctx, socket)
		if ctx.Err() != nil {
			return fmt.Errorf("find the traffic programs that run: %w", ctx.Err())
		}
		if err != nil {
			_ = os.Remove(socket)
			continue
		}
		t.direct(socket, pid)
	}
	if err := t.awaitReports(ctx); err != nil {
		return err
	}
	return t.ensure(ctx)
}

func trafficBuild(path string, config traffic.Config) (string, error) {
	program, err := os.Open(path) //nolint:gosec // The operator's own binary.
	if err != nil {
		return "", fmt.Errorf("open the traffic program: %w", err)
	}
	defer func() { _ = program.Close() }()
	sum := sha256.New()
	if _, err := io.Copy(sum, program); err != nil {
		return "", fmt.Errorf("read the traffic program: %w", err)
	}
	if err := json.NewEncoder(sum).Encode(config); err != nil {
		return "", fmt.Errorf("encode the traffic program's configuration: %w", err)
	}
	return hex.EncodeToString(sum.Sum(nil))[:16], nil
}

func (t *trafficLink) awaitReports(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, trafficReportTimeout)
	defer cancel()
	err := t.await(ctx, func() bool {
		for p := range t.programs {
			if p.report == nil {
				return false
			}
		}
		return true
	})
	if errors.Is(err, context.DeadlineExceeded) {
		return t.killSilent()
	}
	return err
}

func (t *trafficLink) killSilent() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	for p := range t.programs {
		if p.report != nil {
			continue
		}
		t.a.log.Error("killing an earlier traffic program that does not answer", "pid", p.pid)
		if err := unix.Kill(p.pid, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("kill a traffic program that does not answer: %w", err)
		}
	}
	return nil
}

func (t *trafficLink) await(ctx context.Context, holdsLocked func() bool) error {
	for {
		t.mu.Lock()
		done, changes := holdsLocked(), t.changes
		t.mu.Unlock()
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the traffic program: %w", ctx.Err())
		case <-changes:
		}
	}
}

func (t *trafficLink) ensure(ctx context.Context) error {
	t.mu.Lock()
	for p := range t.programs {
		if t.current == nil && p.report.GetBuild() == t.config.Build && !p.report.GetFinishing() && !p.report.GetSuperseded() {
			t.takeOverLocked(p)
		}
	}
	found := t.current != nil || t.retired
	t.mu.Unlock()
	if found {
		return nil
	}
	return t.start(ctx)
}

func (t *trafficLink) start(ctx context.Context) error {
	config := t.config
	config.Control = filepath.Join(t.dir, uuid.NewString()[:8]+".sock")
	pid, err := t.spawn(ctx, config)
	if err != nil {
		return err
	}
	if _, err := traffic.Process(ctx, config.Control); err != nil {
		return fmt.Errorf("the traffic program ended as it started: %w", err)
	}
	p := t.direct(config.Control, pid)
	reported := false
	if err := t.await(ctx, func() bool {
		_, runs := t.programs[p]
		reported = p.report != nil
		return reported || !runs
	}); err != nil {
		return err
	}
	if !reported {
		return errors.New("the traffic program ended as it started")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.takeOverLocked(p)
	t.a.log.Info("traffic program started", "build", config.Build, "pid", pid)
	return nil
}

func (t *trafficLink) takeOverLocked(p *trafficProgram) {
	t.current = p
	t.changedLocked()
	signal(t.a.pods.wake)
}

func (t *trafficLink) spawn(ctx context.Context, config traffic.Config) (int, error) {
	input, err := json.Marshal(config)
	if err != nil {
		return 0, fmt.Errorf("encode the traffic program's configuration: %w", err)
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), t.a.cfg.TrafficPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, fmt.Errorf("start the traffic program: %w", err)
	}
	ready, err := cmd.StdoutPipe()
	if err != nil {
		return 0, fmt.Errorf("start the traffic program: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start the traffic program: %w", err)
	}
	pid := cmd.Process.Pid
	t.mu.Lock()
	t.unreaped[pid] = struct{}{}
	t.mu.Unlock()
	_ = cmd.Process.Release()
	defer func() { _ = ready.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = ready.Close() })
	defer stop()
	_, err = stdin.Write(input)
	if err := errors.Join(err, stdin.Close()); err != nil {
		return 0, fmt.Errorf("configure the traffic program: %w", err)
	}
	_, _ = io.Copy(io.Discard, ready)
	return pid, nil
}

func (t *trafficLink) keep(ctx context.Context) {
	retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
	ticker := time.NewTicker(trafficReapInterval)
	defer ticker.Stop()
	for {
		t.mu.Lock()
		changes, gone := t.changes, t.current == nil && !t.retired
		t.mu.Unlock()
		t.reap()
		if gone {
			t.a.log.Warn("the traffic program ended; starting another")
			if err := t.ensure(ctx); err != nil {
				if ctx.Err() == nil {
					t.a.log.Error("no traffic reaches this host's containers", "error", err)
				}
				if !hostproto.Sleep(ctx, retry.Next()) {
					return
				}
				continue
			}
			retry.Reset()
		}
		select {
		case <-ctx.Done():
			return
		case <-changes:
		case <-ticker.C:
		}
	}
}

func (t *trafficLink) reap() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for pid := range t.unreaped {
		var status unix.WaitStatus
		if reaped, err := unix.Wait4(pid, &status, unix.WNOHANG, nil); reaped == pid || err != nil {
			delete(t.unreaped, pid)
		}
	}
}

func (t *trafficLink) direct(socket string, pid int) *trafficProgram {
	p := &trafficProgram{socket: socket, pid: pid}
	t.mu.Lock()
	t.programs[p] = struct{}{}
	t.mu.Unlock()
	t.a.goOwned(func(ctx context.Context) {
		defer t.forget(p)
		retry := hostproto.NewBackoff(callRetryFirst, callRetryLimit)
		for {
			err := t.attach(ctx, p)
			if ctx.Err() != nil {
				return
			}
			if _, gone := traffic.Process(ctx, socket); gone != nil {
				return
			}
			t.a.log.Warn("the traffic program was let go; attaching again", "pid", pid, "error", err)
			if !hostproto.Sleep(ctx, retry.Next()) {
				return
			}
		}
	})
	return p
}

func (t *trafficLink) forget(p *trafficProgram) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.programs, p)
	t.unreaped[p.pid] = struct{}{}
	if t.current == p {
		t.current = nil
	}
	t.changedLocked()
	if t.a.ctx.Err() == nil {
		_ = os.Remove(p.socket)
	}
}

func (t *trafficLink) attach(ctx context.Context, p *trafficProgram) error {
	conn, err := grpc.NewClient("unix:"+p.socket, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallSendMsgSize(serverlink.MaxMessageBytes)))
	if err != nil {
		return fmt.Errorf("dial the traffic program: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var receiving sync.WaitGroup
	defer receiving.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := hostproto.NewTrafficControlClient(conn).Attach(ctx)
	if err != nil {
		return fmt.Errorf("attach to the traffic program: %w", err)
	}
	failed := make(chan error, 1)
	receiving.Go(func() {
		for {
			report, err := stream.Recv()
			if err != nil {
				failed <- err
				return
			}
			t.reported(p, report)
		}
	})
	pushing := t.pushing
	sent := int64(0)
	for {
		var changes <-chan struct{}
		if pushing == nil {
			state, changed := t.state(p, sent)
			if state != nil {
				if err := stream.Send(state); err != nil {
					return fmt.Errorf("direct the traffic program: %w", err)
				}
				sent = state.GetRevision()
				continue
			}
			changes = changed
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-failed:
			return fmt.Errorf("follow the traffic program: %w", err)
		case <-pushing:
			pushing = nil
		case <-changes:
		}
	}
}

func (t *trafficLink) reported(p *trafficProgram, report *hostproto.TrafficReport) {
	t.mu.Lock()
	began := t.current == p && report.GetListening() && !p.report.GetListening()
	p.report = report
	if t.current == p && report.GetFinishing() && !t.retired {
		t.current = nil
	}
	if began {
		t.changedLocked()
	} else {
		t.notifyLocked()
	}
	t.mu.Unlock()
	for _, id := range report.GetServed() {
		if c := t.a.lookup(id); c != nil {
			c.served()
		}
	}
	signal(t.a.pods.used)
}

func (t *trafficLink) state(p *trafficProgram, sent int64) (*hostproto.TrafficState, <-chan struct{}) {
	t.mu.Lock()
	changes, version := t.changes, t.version
	current, retired := t.current, t.retired
	superseded := current != p
	finish := retired || superseded && t.released && current != nil && current.report.GetListening()
	t.mu.Unlock()
	if version == sent || current == nil && !retired {
		return nil, changes
	}
	return &hostproto.TrafficState{
		Revision: version, Containers: t.containers(), Networks: t.a.pods.networksNow(), Superseded: superseded, Finish: finish,
	}, nil
}

func (t *trafficLink) containers() []*hostproto.TrafficContainer {
	var told []*hostproto.TrafficContainer
	for _, c := range t.a.containersAsAttached() {
		if state := c.trafficState(); state != nil {
			told = append(told, state)
		}
	}
	return told
}

// containersAsAttached orders the containers so that the last of those that
// had one address has it.
func (a *Agent) containersAsAttached() []*container {
	attached := func(c *container) int64 {
		if network := c.podNetwork.Load(); network != nil {
			return network.attached
		}
		return 0
	}
	return slices.SortedFunc(slices.Values(a.trackedContainers()), func(a, b *container) int {
		return cmp.Compare(attached(a), attached(b))
	})
}

func (c *container) trafficState() *hostproto.TrafficContainer {
	select {
	case <-c.gone:
		return nil
	default:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.link == nil || c.phase == hostproto.ContainerPhase_CONTAINER_PHASE_EXITED {
		return nil
	}
	state := &hostproto.TrafficContainer{
		ContainerId: c.id, StorageEndpoints: c.storage.Endpoints(), Admits: c.supervisorAdmits, Away: c.away != nil,
		Traceparents: map[string]string{}, Database: c.pod.GetDatabaseNode() != nil,
	}
	if network := c.podNetwork.Load(); network != nil {
		state.Address = new(network.address.String())
	}
	for _, t := range c.traces {
		if t.traceparent != nil {
			state.Traceparents[t.task] = *t.traceparent
		}
	}
	return state
}

func (t *trafficLink) changedLocked() int64 {
	t.version++
	t.notifyLocked()
	return t.version
}

func (t *trafficLink) notifyLocked() {
	close(t.changes)
	t.changes = make(chan struct{})
}

func (t *trafficLink) changed() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changedLocked()
}

func (t *trafficLink) apply(ctx context.Context) error {
	version := t.changed()
	return t.await(ctx, func() bool {
		if t.current == nil && !t.retired {
			return false
		}
		for p := range t.programs {
			if p.report.GetApplied() < version {
				return false
			}
		}
		return true
	})
}

func (t *trafficLink) startDirecting() { close(t.pushing) }

func (t *trafficLink) finishOthers() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.released = true
	t.changedLocked()
}

func (t *trafficLink) finishAll(ctx context.Context) error {
	t.mu.Lock()
	t.retired = true
	t.mu.Unlock()
	return t.apply(ctx)
}

func (t *trafficLink) port() (uint16, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == nil {
		return 0, false
	}
	port := t.current.report.GetPort()
	if port < 1 || port > math.MaxUint16 {
		return 0, false
	}
	return uint16(port), true
}

func (t *trafficLink) podAddress() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == nil {
		return ""
	}
	return t.current.report.GetPodAddress()
}

func (t *trafficLink) usedPods() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	used := map[string]struct{}{}
	for p := range t.programs {
		for _, id := range p.report.GetUsedPods() {
			used[id] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(used))
}

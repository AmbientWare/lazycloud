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
	trafficRetryFirst    = 100 * time.Millisecond
	trafficRetryLimit    = 5 * time.Second
)

// trafficLink starts the host's traffic program and directs it. One that an
// earlier agent started with the same build and configuration goes on; any
// other finishes beside the one that takes over.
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
	ended    map[int]struct{}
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
		ended:    map[int]struct{}{},
	}
}

func (c Config) server() serverlink.Server {
	return serverlink.Server{Address: c.Server, CA: c.ServerCA, Plaintext: c.ServerPlaintext}
}

// configure sets what a program of this release runs with.
func (t *trafficLink) configure(gateway netip.Addr, podAddress string, identity podIdentity) error {
	t.config = traffic.Config{
		Server: t.a.cfg.server(), HostToken: t.a.identity.HostToken, SocketDir: t.a.cfg.SocketDir,
		Gateway: gateway, PodAddress: podAddress, Certificate: identity.Certificate, Key: identity.Key,
	}
	build, err := trafficBuild(t.a.cfg.TrafficPath, t.config)
	if err != nil {
		return err
	}
	t.config.Build = build
	return nil
}

// open returns once a program of this release, with what was configured,
// carries the host's traffic.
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
		t.a.log.Warn("an earlier traffic program does not answer; another takes over")
		return nil
	}
	return err
}

// await returns once held, which reads what mu guards, is true.
func (t *trafficLink) await(ctx context.Context, held func() bool) error {
	for {
		t.mu.Lock()
		done, changes := held(), t.changes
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
		if t.current == nil && p.report.GetBuild() == t.config.Build && !p.report.GetFinishing() {
			t.current = p
			t.changedLocked()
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
	t.current = p
	t.changedLocked()
	t.a.log.Info("traffic program started", "build", config.Build, "pid", pid)
	return nil
}

// spawn returns once the program serves config.Control or has ended. It
// outlives this process.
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
	t.ended[pid] = struct{}{}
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

// keep starts another program when the current one ended.
func (t *trafficLink) keep(ctx context.Context) {
	retry := hostproto.NewBackoff(trafficRetryFirst, trafficRetryLimit)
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

// reap collects the programs that ended and are this process's children, as
// those an earlier agent started are when it became this one in place.
func (t *trafficLink) reap() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for pid := range t.ended {
		var status unix.WaitStatus
		if reaped, err := unix.Wait4(pid, &status, unix.WNOHANG, nil); reaped == pid || err != nil {
			delete(t.ended, pid)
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
		retry := hostproto.NewBackoff(trafficRetryFirst, trafficRetryLimit)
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
	t.ended[p.pid] = struct{}{}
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

// state is what p is told next, or nil with what to wait for when it was
// told everything.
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
	attached := func(c *container) int64 {
		if network := c.podNetwork.Load(); network != nil {
			return network.attached
		}
		return 0
	}
	// The last container told of an address has it.
	tracked := slices.SortedFunc(slices.Values(t.a.trackedContainers()), func(a, b *container) int {
		return cmp.Compare(attached(a), attached(b))
	})
	var told []*hostproto.TrafficContainer
	for _, c := range tracked {
		if state := c.trafficState(); state != nil {
			told = append(told, state)
		}
	}
	return told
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

// changed has the programs told what the agent knows now. No container's mu
// is held in the call.
func (t *trafficLink) changed() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changedLocked()
}

// apply returns once what the agent knows now holds in every program.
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

// adopted starts telling the programs what the agent knows. Before it knew
// every container that runs here, one it left out would be taken for gone.
func (t *trafficLink) adopted() { close(t.pushing) }

// release has the other programs finish: nothing is redirected to them any
// more.
func (t *trafficLink) release() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.released = true
	t.changedLocked()
}

// retire has every program finish and starts no other.
func (t *trafficLink) retire(ctx context.Context) error {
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
	return uint16(t.current.report.GetPort()), true //nolint:gosec // a TCP port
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

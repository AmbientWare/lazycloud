package supervisor

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const (
	databaseStatusInterval = time.Second
	databaseStatusTimeout  = 5 * time.Second
	databaseApplyTimeout   = 5 * time.Minute
	databaseRestartExit    = 75
	databaseRebuildExit    = 77
	maxDatabaseOutput      = 64 << 10

	databasePrimary = "primary"
	databaseStandby = "standby"
)

type engineState struct {
	role          hostproto.DatabaseRole
	up            bool
	peerConnected bool
	peerSync      bool
	lagBytes      int64
	rebuild       bool
}

func (e engineState) withoutLag() engineState {
	e.lagBytes = 0
	return e
}

type databaseNode struct {
	sup      *Supervisor
	pod      *hostproto.PodProcess
	client   hostproto.ContainerLinkClient
	directed chan struct{}
	answers  chan bool

	mu        sync.Mutex
	held      *hostproto.DatabaseNodeDirective
	directive *hostproto.DatabaseNodeDirective
	state     engineState
	sent      engineState
	sequence  uint64
	interrupt context.CancelFunc
}

func newDatabaseNode(s *Supervisor, pod *hostproto.PodProcess, client hostproto.ContainerLinkClient) *databaseNode {
	return &databaseNode{sup: s, pod: pod, client: client, directed: make(chan struct{}, 1), answers: make(chan bool, 1)}
}

func (n *databaseNode) current() *hostproto.DatabaseNodeDirective {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.directive
}

func (n *databaseNode) observe(state engineState, directive, applying *hostproto.DatabaseNodeDirective) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !proto.Equal(directive, n.directive) || (applying != nil && !proto.Equal(applying, directive)) {
		state.peerSync = false
	}
	n.state = state
	if n.interrupt != nil && state.withoutLag() != n.sent.withoutLag() {
		n.interrupt()
	}
}

func (n *databaseNode) poll(ctx context.Context) {
	retry := hostproto.NewBackoff(minBackoff, maxBackoff)
	for ctx.Err() == nil {
		directive, superseded, err := n.report(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			retry.Reset()
			n.receive(directive)
		case superseded:
		default:
			n.sup.log.Warn("database node report failed", "error", err)
			if !hostproto.Sleep(ctx, retry.Next()) {
				return
			}
		}
	}
}

func (n *databaseNode) report(ctx context.Context) (directive *hostproto.DatabaseNodeDirective, superseded bool, err error) {
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	n.mu.Lock()
	n.sequence++
	n.sent, n.interrupt = n.state, cancel
	report := &hostproto.DatabaseNodeReport{
		Sequence: n.sequence, Held: n.held,
		Role: n.sent.role, EngineUp: n.sent.up, PeerConnected: n.sent.peerConnected, PeerSync: n.sent.peerSync, LagBytes: n.sent.lagBytes,
		Rebuild: n.sent.rebuild,
	}
	n.mu.Unlock()
	directive, err = n.client.DatabaseNode(callCtx, report, grpc.WaitForReady(true))
	n.mu.Lock()
	defer n.mu.Unlock()
	n.interrupt = nil
	return directive, n.state.withoutLag() != n.sent.withoutLag(), err
}

func (n *databaseNode) receive(directive *hostproto.DatabaseNodeDirective) {
	may := directive.GetRebuild()
	if may {
		directive.Rebuild = false
	}
	n.mu.Lock()
	n.held = directive
	changed := directive.GetRole() != hostproto.DatabaseRole_DATABASE_ROLE_UNSPECIFIED && !proto.Equal(directive, n.directive)
	if changed {
		n.directive = directive
		n.state.peerSync = false
	}
	answered := n.sent.rebuild && n.state.rebuild
	if answered {
		n.state.rebuild = false
	}
	n.mu.Unlock()
	if answered {
		n.answers <- may
	}
	if !changed {
		return
	}
	n.sup.log.Info("database node directed", "role", databaseRoleName(directive.GetRole()), "epoch", directive.GetEpoch(), "sync", directive.GetSync())
	select {
	case n.directed <- struct{}{}:
	default:
	}
}

// awaitRebuild reports that the engine asks to rebuild until the server's
// answer to such a report lets it, or directs the node otherwise than ran.
// An answer counts only when its report was sent after the engine stopped:
// an earlier one may predate a report that the engine streams, which makes
// the node promotable again.
func (n *databaseNode) awaitRebuild(ctx context.Context, drain <-chan struct{}, ran *hostproto.DatabaseNodeDirective) (rebuild, answered bool) {
	for {
		n.observe(engineState{rebuild: true}, nil, nil)
		select {
		case <-ctx.Done():
			return false, false
		case <-drain:
			return false, false
		case may := <-n.answers:
			if may || !proto.Equal(n.current(), ran) {
				return may, true
			}
		}
	}
}

func (n *databaseNode) manage(ctx context.Context, applied *hostproto.DatabaseNodeDirective, restart chan<- struct{}) {
	var applying sync.WaitGroup
	defer applying.Wait()
	exits := make(chan uint8, 1)
	var pending *hostproto.DatabaseNodeDirective
	failed := false
	ticker := time.NewTicker(databaseStatusInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case code := <-exits:
			switch {
			case ctx.Err() != nil:
				return
			case code == 0:
				applied, failed = pending, false
			case code == databaseRestartExit:
				restart <- struct{}{}
				return
			default:
				failed = true
			}
			pending = nil
			continue
		case <-n.directed:
		case <-ticker.C:
		}
		directive := n.current()
		state, asksApply := n.status(ctx, directive)
		if ctx.Err() != nil {
			return
		}
		n.observe(state, directive, pending)
		if !state.up || pending != nil || (!asksApply && !failed && proto.Equal(directive, applied)) {
			continue
		}
		pending = directive
		applying.Go(func() { exits <- n.apply(ctx, directive) })
	}
}

func (n *databaseNode) status(ctx context.Context, directive *hostproto.DatabaseNodeDirective) (state engineState, asksApply bool) {
	out, code := n.run(ctx, n.pod.GetDatabaseNode().GetStatus(), databaseStatusTimeout, directive, false)
	if code != 0 {
		return engineState{}, false
	}
	state.up = true
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "role":
			state.role = databaseRoleNamed(value)
		case "peer_connected":
			state.peerConnected = value == "1"
		case "peer_sync":
			state.peerSync = value == "1"
		case "apply":
			asksApply = value == "1"
		case "lag_bytes":
			if lag, err := strconv.ParseInt(value, 10, 64); err == nil {
				state.lagBytes = lag
			}
		}
	}
	return state, asksApply
}

func (n *databaseNode) apply(ctx context.Context, directive *hostproto.DatabaseNodeDirective) uint8 {
	out, code := n.run(ctx, n.pod.GetDatabaseNode().GetApply(), databaseApplyTimeout, directive, true)
	switch {
	case ctx.Err() != nil:
	case code == 0, code == databaseRestartExit:
		n.sup.log.Info("database node applied its directive", "epoch", directive.GetEpoch(), "restart", code == databaseRestartExit)
	default:
		n.sup.log.Error("database node could not apply its directive", "epoch", directive.GetEpoch(), "code", code, "output", n.sup.redact.all(out))
	}
	return code
}

func (n *databaseNode) run(ctx context.Context, command []string, timeout time.Duration, directive *hostproto.DatabaseNodeDirective, withStderr bool) (string, uint8) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &cappedOutput{}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = n.pod.GetWorkingDirectory()
	cmd.Env = databaseEnvironment(directive, false)
	cmd.Stdout = out
	if withStderr {
		cmd.Stderr = out
	}
	cmd.WaitDelay = outputDrainGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := n.sup.children.start(cmd); err != nil {
		return err.Error(), failedExit
	}
	leader := &groupLeader{pid: cmd.Process.Pid}
	release := context.AfterFunc(ctx, func() { leader.signalGroup(unix.SIGKILL) })
	defer release()
	code := exitCode(n.sup.children.wait(cmd, leader.markExited))
	return string(out.kept), code
}

type cappedOutput struct {
	kept []byte
}

func (c *cappedOutput) Write(p []byte) (int, error) {
	c.kept = append(c.kept, p[:min(len(p), maxDatabaseOutput-len(c.kept))]...)
	return len(p), nil
}

func databaseEnvironment(directive *hostproto.DatabaseNodeDirective, rebuild bool) []string {
	sync := "0"
	if directive.GetSync() {
		sync = "1"
	}
	may := "0"
	if rebuild {
		may = "1"
	}
	standby := "0"
	if directive.GetStandby() {
		standby = "1"
	}
	return append(containerEnvironment(),
		"LAZYCLOUD_DATABASE_REBUILD="+may,
		"LAZYCLOUD_DATABASE_STANDBY="+standby,
		"LAZYCLOUD_DATABASE_ROLE="+databaseRoleName(directive.GetRole()),
		"LAZYCLOUD_DATABASE_EPOCH="+strconv.FormatInt(directive.GetEpoch(), 10),
		"LAZYCLOUD_DATABASE_SYNC="+sync,
		"LAZYCLOUD_DATABASE_PRIMARY_HOST="+directive.GetPrimaryHost(),
		"LAZYCLOUD_DATABASE_PRIMARY_PORT="+strconv.Itoa(int(directive.GetPrimaryPort())),
	)
}

func databaseRoleName(role hostproto.DatabaseRole) string {
	switch role {
	case hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY:
		return databasePrimary
	case hostproto.DatabaseRole_DATABASE_ROLE_STANDBY:
		return databaseStandby
	case hostproto.DatabaseRole_DATABASE_ROLE_UNSPECIFIED:
	}
	return ""
}

func databaseRoleNamed(name string) hostproto.DatabaseRole {
	switch name {
	case databasePrimary:
		return hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY
	case databaseStandby:
		return hostproto.DatabaseRole_DATABASE_ROLE_STANDBY
	}
	return hostproto.DatabaseRole_DATABASE_ROLE_UNSPECIFIED
}

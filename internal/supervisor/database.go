package supervisor

import (
	"context"
	"io"
	"os"
	"os/exec"
	"slices"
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
	// Each status is a new session in the engine, which a database without a
	// standby pays for out of its own CPU and needs only to be seen up.
	databaseAloneInterval = 10 * time.Second
	databaseStatusTimeout = 5 * time.Second
	databaseApplyTimeout  = 5 * time.Minute
	databaseRestartExit   = 75
	databaseRebuildExit   = 77
	maxDatabaseOutput     = 64 << 10

	databasePrimary = "primary"
	databaseStandby = "standby"
)

type engineState struct {
	role          hostproto.DatabaseRole
	up            bool
	peerConnected bool
	peerSync      bool
	lagBytes      int64
	memoryUsed    *int64
	rebuild       bool
	credentials   int64
	refused       []string
}

func (e engineState) withoutUse() engineState {
	e.lagBytes, e.memoryUsed = 0, nil
	return e
}

func (e engineState) equal(o engineState) bool {
	return e.role == o.role && e.up == o.up && e.peerConnected == o.peerConnected && e.peerSync == o.peerSync &&
		e.lagBytes == o.lagBytes && e.memoryUsed == o.memoryUsed && e.rebuild == o.rebuild && e.credentials == o.credentials && slices.Equal(e.refused, o.refused)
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
	state.credentials, state.refused = n.state.credentials, n.state.refused
	n.state = state
	if n.interrupt != nil && !state.withoutUse().equal(n.sent.withoutUse()) {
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
		Role: n.sent.role, EngineUp: n.sent.up, PeerConnected: n.sent.peerConnected, PeerSync: n.sent.peerSync, LagBytes: n.sent.lagBytes, MemoryUsedBytes: n.sent.memoryUsed,
		Rebuild: n.sent.rebuild, CredentialsApplied: n.sent.credentials, CredentialsFailed: n.sent.refused,
	}
	n.mu.Unlock()
	directive, err = n.client.DatabaseNode(callCtx, report, grpc.WaitForReady(true))
	n.mu.Lock()
	defer n.mu.Unlock()
	n.interrupt = nil
	return directive, !n.state.withoutUse().equal(n.sent.withoutUse()), err
}

func (n *databaseNode) receive(directive *hostproto.DatabaseNodeDirective) {
	may := directive.GetRebuild()
	if may {
		directive.Rebuild = false
	}
	held := proto.CloneOf(directive)
	held.Secrets = nil
	n.mu.Lock()
	n.held = held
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

func (n *databaseNode) tookCredentials(version int64, refused []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.state.credentials, n.state.refused = version, refused
	if n.interrupt != nil && (n.sent.credentials != version || !slices.Equal(n.sent.refused, refused)) {
		n.interrupt()
	}
}

func (n *databaseNode) manage(ctx context.Context, applied *hostproto.DatabaseNodeDirective, restart chan<- struct{}) {
	var applying sync.WaitGroup
	defer applying.Wait()
	exits := make(chan applyExit, 1)
	var pending *hostproto.DatabaseNodeDirective
	failed, took, refused := false, false, false
	var refusedAt time.Time
	next := time.NewTimer(databaseStatusInterval)
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case exit := <-exits:
			switch code := exit.code; {
			case ctx.Err() != nil:
				return
			case code == 0:
				applied, failed, took = pending, false, true
				if exit.credentials {
					refused, refusedAt = len(exit.refused) > 0, time.Now()
					n.tookCredentials(pending.GetCredentialsVersion(), exit.refused)
				}
			case code == databaseRestartExit:
				restart <- struct{}{}
				return
			default:
				failed = true
			}
			pending = nil
			continue
		case <-n.directed:
		case <-next.C:
		}
		directive := n.current()
		state, asksApply := n.status(ctx, directive)
		if ctx.Err() != nil {
			return
		}
		n.observe(state, directive, pending)
		settled := !asksApply && !failed && took && proto.Equal(directive, applied)
		if alone := directive.GetRole() == hostproto.DatabaseRole_DATABASE_ROLE_PRIMARY && !directive.GetStandby(); state.up && settled && !refused && alone {
			next.Reset(databaseAloneInterval)
		} else {
			next.Reset(databaseStatusInterval)
		}
		if !state.up || pending != nil || (settled && (!refused || time.Since(refusedAt) < n.sup.cfg.RefusedCredentialRetry)) {
			continue
		}
		pending = directive
		applying.Go(func() { exits <- n.apply(ctx, directive) })
	}
}

type applyExit struct {
	code        uint8
	credentials bool
	refused     []string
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
		case "memory_used_bytes":
			if used, err := strconv.ParseInt(value, 10, 64); err == nil {
				state.memoryUsed = &used
			}
		}
	}
	return state, asksApply
}

func (n *databaseNode) apply(ctx context.Context, directive *hostproto.DatabaseNodeDirective) applyExit {
	out, code := n.run(ctx, n.pod.GetDatabaseNode().GetApply(), databaseApplyTimeout, directive, true)
	exit := applyExit{code: code}
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if name, found := strings.CutPrefix(line, "credential_failed="); found {
			exit.refused = append(exit.refused, name)
		}
		exit.credentials = exit.credentials || line == "credentials_applied=1"
	}
	switch {
	case ctx.Err() != nil:
	case code == 0, code == databaseRestartExit:
		n.sup.log.Info("database node applied its directive", "epoch", directive.GetEpoch(), "credentials", directive.GetCredentialsVersion(),
			"refused", exit.refused, "restart", code == databaseRestartExit)
	default:
		n.sup.log.Error("database node could not apply its directive", "epoch", directive.GetEpoch(), "code", code,
			"output", n.sup.redact.all(withoutSecrets(out, directive.GetSecrets())))
	}
	return exit
}

func withoutSecrets(out string, held *hostproto.DatabaseNodeSecrets) string {
	pairs := []string{}
	for _, p := range []string{held.GetEnginePassword(), held.GetReplicationPassword()} {
		if p != "" {
			pairs = append(pairs, p, Redacted)
		}
	}
	for _, c := range held.GetCredentials() {
		if c.GetVerifier() != "" {
			pairs = append(pairs, c.GetVerifier(), Redacted)
		}
	}
	return strings.NewReplacer(pairs...).Replace(out)
}

func (n *databaseNode) run(ctx context.Context, command []string, timeout time.Duration, directive *hostproto.DatabaseNodeDirective, withStderr bool) (string, uint8) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &cappedOutput{}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = n.pod.GetWorkingDirectory()
	cmd.Env, cmd.Stdin = databaseEnvironment(directive, false), databaseSecrets(directive)
	cmd.Stdout = out
	if withStderr {
		cmd.Stderr = out
	}
	cmd.WaitDelay = outputDrainGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if uid := n.pod.GetDatabaseNode().GetPlatformUid(); int(uid) != os.Getuid() {
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}}
	}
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

func databaseSecrets(directive *hostproto.DatabaseNodeDirective) io.Reader {
	held := directive.GetSecrets()
	var b strings.Builder
	b.WriteString(held.GetEnginePassword() + "\n" + held.GetReplicationPassword() + "\n")
	for _, c := range held.GetCredentials() {
		b.WriteString(c.GetUsername() + " " + databaseAccessName(c.GetAccess()) + " " + c.GetVerifier() + " " + c.GetId() + "\n")
	}
	return strings.NewReader(b.String())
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

func databaseAccessName(access hostproto.DatabaseAccess) string {
	switch access {
	case hostproto.DatabaseAccess_DATABASE_ACCESS_ADMIN:
		return "admin"
	case hostproto.DatabaseAccess_DATABASE_ACCESS_READ_WRITE:
		return "read_write"
	case hostproto.DatabaseAccess_DATABASE_ACCESS_READ_ONLY:
		return "read_only"
	case hostproto.DatabaseAccess_DATABASE_ACCESS_UNSPECIFIED:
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

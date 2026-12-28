package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const DefaultJoinTTL = 30 * time.Minute

// Machine is a joined machine as its account sees it.
type Machine struct {
	ID             HostID
	Name           string
	Workspaces     []string
	Phase          Phase
	PhaseMessage   string
	PhaseAt        time.Time
	Failure        *Failure
	Connected      bool
	CPUMillis      cpu.Millis
	MemoryBytes    int64
	GPUType        string
	GPUCount       int
	CapacityState  CapacityState
	CapacityReason string
	Preflight      []PreflightCheck
	AgentVersion   string
	LastSeenAt     *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	// Architecture is what the machine's agent reported when it joined, ""
	// until it has.
	Architecture string
}

// Schedulable reports whether new work can be placed on the machine.
func (m Machine) Schedulable() bool {
	return m.Phase == PhaseReady && m.Connected && m.CapacityState == CapacityAvailable
}

// Lifecycle is the phase the machine's account is shown, and what it means.
func (m Machine) Lifecycle() (Lifecycle, string) {
	return lifecycleOf(m.Phase, m.PhaseMessage, m.Connected)
}

// Remediation lists what the host owner must fix: the remediation of every
// failed check.
func (m Machine) Remediation() []string {
	var out []string
	for _, c := range m.Preflight {
		if !c.OK && c.Remediation != "" {
			out = append(out, c.Remediation)
		}
	}
	return out
}

// PreflightCheck is one check a host ran before joining.
type PreflightCheck struct {
	Name        string `json:"name"`
	OK          bool   `json:"ok"`
	Message     string `json:"message"`
	Severity    string `json:"severity"`
	Remediation string `json:"remediation"`
}

type JoinCommand struct {
	Command   string
	ExpiresAt time.Time
	Machine   Machine
}

// MachineJoin is a request to mint a machine join command.
type MachineJoin struct {
	Account identity.UserID
	Name    string
	// Workspaces the machine serves; the caller checked the account owns
	// each.
	Workspaces []uuid.UUID
	GPUs       []string
	TTL        time.Duration
}

// CreateMachineJoin creates the named machine, or reuses one that never
// joined or failed its checks, sets the workspaces it serves and mints a
// single-use join token bound to it. Unused earlier tokens stop working.
func (c *Compute) CreateMachineJoin(ctx context.Context, req MachineJoin) (JoinCommand, error) {
	release, err := c.queries.TargetRelease(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return JoinCommand{}, &apitypes.Error{Code: apitypes.Unavailable, Message: "no agent release is published"}
	}
	if err != nil {
		return JoinCommand{}, fmt.Errorf("read agent release: %w", err)
	}
	ttl := req.TTL
	if ttl == 0 {
		ttl = DefaultJoinTTL
	}
	token, digest, err := identity.NewToken()
	if err != nil {
		return JoinCommand{}, err
	}
	account := uuid.UUID(req.Account)
	gpu := ""
	if len(req.GPUs) > 0 {
		gpu = req.GPUs[0]
	}
	var host uuid.UUID
	var expires time.Time
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		if ws, err := q.MachineNameConflict(ctx, MachineNameConflictParams{
			Name: req.Name, AccountID: account, WorkspaceIds: req.Workspaces,
		}); err == nil {
			return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("machine %q already serves workspace %q under another owner", req.Name, ws)}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check machine name: %w", err)
		}
		existing, err := q.LockMachineByName(ctx, LockMachineByNameParams{AccountID: &account, Name: req.Name})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			host, err = q.InsertMachine(ctx, InsertMachineParams{Name: req.Name, AccountID: &account, GpuType: gpu})
			if database.IsUniqueViolation(err) {
				return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("machine %q is already joined", req.Name)}
			}
			if err != nil {
				return fmt.Errorf("insert machine: %w", err)
			}
		case err != nil:
			return fmt.Errorf("lock machine: %w", err)
		case Phase(existing.Phase) != PhaseRequested && Phase(existing.Phase) != PhaseFailed:
			return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
				"machine %q is already joined; delete it with `lazycloud machine delete %s` before joining another under that name", req.Name, req.Name)}
		default:
			host = existing.ID
			if err := q.ResetMachine(ctx, ResetMachineParams{ID: host, GpuType: gpu}); err != nil {
				return fmt.Errorf("reset machine: %w", err)
			}
		}
		if err := q.ReplaceMachineWorkspaces(ctx, ReplaceMachineWorkspacesParams{HostID: host, WorkspaceIds: req.Workspaces}); err != nil {
			return fmt.Errorf("set machine workspaces: %w", err)
		}
		if err := q.RevokeMachineJoinTokens(ctx, &host); err != nil {
			return fmt.Errorf("revoke join tokens: %w", err)
		}
		expires, err = q.InsertJoinToken(ctx, InsertJoinTokenParams{TokenHash: digest, TtlSeconds: ttl.Seconds(), HostID: &host})
		if err != nil {
			return fmt.Errorf("insert join token: %w", err)
		}
		return notifyMachines(ctx, tx, host)
	})
	if err != nil {
		return JoinCommand{}, fmt.Errorf("create machine join: %w", err)
	}
	machine, err := c.machine(ctx, HostID(host))
	if err != nil {
		return JoinCommand{}, err
	}
	return JoinCommand{Command: c.joinCommand(token, release), ExpiresAt: expires, Machine: machine}, nil
}

func (c *Compute) joinCommand(token string, release TargetReleaseRow) string {
	args := append(c.installArgs(release.Version), "--join-token", hostproto.ShellQuote(token), "--background")
	if release.Sha256Amd64 != nil {
		args = append(args, "--agent-amd64-sha256", hostproto.ShellQuote(*release.Sha256Amd64))
	}
	if release.Sha256Arm64 != nil {
		args = append(args, "--agent-arm64-sha256", hostproto.ShellQuote(*release.Sha256Arm64))
	}
	return "curl -fsSL " + hostproto.ShellQuote(c.config.InstallURL+"/install/agent") + " | " + `sh -c 'if [ "$(id -u)" -eq 0 ]; then exec sh -s -- "$@"; else exec sudo sh -s -- "$@"; fi' -- ` +
		strings.Join(args, " ")
}

func (c *Compute) installArgs(version string) []string {
	args := []string{"--gateway", hostproto.ShellQuote(c.config.InstallURL), "--server", hostproto.ShellQuote(c.config.ServerAddress)}
	if c.config.ServerPlaintext {
		args = append(args, "--server-plaintext")
	}
	return append(args, "--agent-version", hostproto.ShellQuote(version))
}

// PlaintextAgents reports whether agents dial address without TLS: only
// when the server terminates no TLS itself and the address is loopback.
// Behind an ingress that terminates TLS the address is not loopback, so
// agents use TLS.
func PlaintextAgents(address string, serverTLS bool) bool {
	return !serverTLS && hostproto.LoopbackAddress(address)
}

// AccountMachines lists the account's machines by name after the cursor
// name.
func (c *Compute) AccountMachines(ctx context.Context, account identity.UserID, after string, limit int) ([]Machine, error) {
	id := uuid.UUID(account)
	rows, err := c.queries.AccountMachines(ctx, AccountMachinesParams{AccountID: &id, AfterName: after, MaxRows: arith.ClampInt32(limit)})
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	out := make([]Machine, 0, len(rows))
	for _, row := range rows {
		m, err := machineOf(MachineByIDRow(row))
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// WorkspaceMachines lists the machines that serve a workspace.
func (c *Compute) WorkspaceMachines(ctx context.Context, workspace identity.WorkspaceID, after string, limit int) ([]Machine, error) {
	rows, err := c.queries.WorkspaceMachines(ctx, WorkspaceMachinesParams{
		WorkspaceID: uuid.UUID(workspace), AfterName: after, MaxRows: arith.ClampInt32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list workspace machines: %w", err)
	}
	out := make([]Machine, 0, len(rows))
	for _, row := range rows {
		m, err := machineOf(MachineByIDRow(row))
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (c *Compute) machine(ctx context.Context, id HostID) (Machine, error) {
	row, err := c.queries.MachineByID(ctx, uuid.UUID(id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Machine{}, apitypes.Missing(ErrNotFound, "machine %s", uuid.UUID(id))
	}
	if err != nil {
		return Machine{}, fmt.Errorf("read machine: %w", err)
	}
	return machineOf(row)
}

func machineOf(row MachineByIDRow) (Machine, error) {
	m := Machine{
		ID: HostID(row.ID), Name: row.Name, Workspaces: row.Workspaces,
		Phase: Phase(row.Phase), PhaseMessage: row.PhaseMessage, PhaseAt: row.PhaseAt,
		Connected: connected(row.State, row.LastSeenAt, time.Now()),
		CPUMillis: row.CpuMillis, MemoryBytes: row.MemoryBytes, GPUType: row.GpuType, GPUCount: int(row.GpuCount),
		CapacityState: CapacityState(row.CapacityState), CapacityReason: row.CapacityReason,
		AgentVersion: row.AgentVersion, LastSeenAt: row.LastSeenAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		Architecture: row.Architecture,
	}
	if row.Failure != nil {
		f := Failure(*row.Failure)
		m.Failure = &f
	}
	if err := json.Unmarshal(row.Preflight, &m.Preflight); err != nil {
		return Machine{}, fmt.Errorf("decode the preflight of machine %s: %w", row.Name, err)
	}
	if m.Workspaces == nil {
		m.Workspaces = []string{}
	}
	return m, nil
}

func connected(state string, lastSeen *time.Time, now time.Time) bool {
	return HostState(state) == HostOnline && lastSeen != nil && now.Sub(*lastSeen) < LivenessTimeout
}

// UpdateMachineWorkspaces replaces the workspaces a machine serves. A
// workspace whose deployments still pin the machine cannot be dropped.
func (c *Compute) UpdateMachineWorkspaces(ctx context.Context, account identity.UserID, machine string, workspaces []uuid.UUID) (Machine, error) {
	acct := uuid.UUID(account)
	var host uuid.UUID
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		row, err := q.LockAccountMachine(ctx, LockAccountMachineParams{AccountID: &acct, Machine: machine})
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && Phase(row.Phase) == PhaseDeleted) {
			return &apitypes.Error{Code: apitypes.NotFound, Message: fmt.Sprintf("machine not found: %s", machine)}
		}
		if err != nil {
			return fmt.Errorf("lock machine: %w", err)
		}
		host = row.ID
		if ws, err := q.MachineNameConflict(ctx, MachineNameConflictParams{Name: row.Name, AccountID: acct, WorkspaceIds: workspaces}); err == nil {
			return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("machine %q already serves workspace %q under another owner", row.Name, ws)}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("check machine name: %w", err)
		}
		current, err := q.MachineWorkspaceIDs(ctx, host)
		if err != nil {
			return fmt.Errorf("read machine workspaces: %w", err)
		}
		var dropped []uuid.UUID
		for _, ws := range current {
			if !containsUUID(workspaces, ws) {
				dropped = append(dropped, ws)
			}
		}
		if len(dropped) > 0 {
			pinned, err := q.PinnedDeployments(ctx, PinnedDeploymentsParams{WorkspaceIds: dropped, Name: row.Name})
			if err != nil {
				return fmt.Errorf("check pinned deployments: %w", err)
			}
			if len(pinned) > 0 {
				return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf(
					"workloads in %s still name machine %q; remove them before dropping those workspaces", strings.Join(pinned, ", "), row.Name)}
			}
		}
		if err := q.ReplaceMachineWorkspaces(ctx, ReplaceMachineWorkspacesParams{HostID: host, WorkspaceIds: workspaces}); err != nil {
			return fmt.Errorf("set machine workspaces: %w", err)
		}
		if err := c.containers.DrainHostWorkspaces(ctx, tx, HostID(host), dropped); err != nil {
			return err
		}
		return notifyMachines(ctx, tx, host)
	})
	if err != nil {
		return Machine{}, fmt.Errorf("update machine: %w", err)
	}
	return c.machine(ctx, HostID(host))
}

// DeleteMachine retires an account's machine by id or name: its host token
// stops working and its live containers stop in the same transaction, so
// their running attempts retry. Deleting a deleted machine succeeds.
func (c *Compute) DeleteMachine(ctx context.Context, account identity.UserID, machine string) error {
	acct := uuid.UUID(account)
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		row, err := q.LockAccountMachine(ctx, LockAccountMachineParams{AccountID: &acct, Machine: machine})
		if errors.Is(err, pgx.ErrNoRows) {
			return &apitypes.Error{Code: apitypes.NotFound, Message: fmt.Sprintf("machine not found: %s", machine)}
		}
		if err != nil {
			return fmt.Errorf("lock machine: %w", err)
		}
		if Phase(row.Phase) == PhaseDeleted {
			return nil
		}
		message := PhaseDeleted.Message()
		if row.Enrolled {
			message = "Deleted; the machine's credential was revoked"
		}
		if err := q.RetireMachine(ctx, RetireMachineParams{ID: row.ID, Message: message}); err != nil {
			return fmt.Errorf("retire machine: %w", err)
		}
		if err := q.RevokeMachineJoinTokens(ctx, &row.ID); err != nil {
			return fmt.Errorf("revoke join tokens: %w", err)
		}
		if _, err := c.containers.StopHostContainers(ctx, tx, HostID(row.ID), "the machine was deleted"); err != nil {
			return err
		}
		return notifyMachines(ctx, tx, row.ID)
	})
	if err != nil {
		return fmt.Errorf("delete machine: %w", err)
	}
	return nil
}

func containsUUID(list []uuid.UUID, id uuid.UUID) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

func notifyMachines(ctx context.Context, tx pgx.Tx, hosts ...uuid.UUID) error {
	ids := make([]string, len(hosts))
	for n, host := range hosts {
		ids[n] = host.String()
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelHost, ids); err != nil {
		return err
	}
	return database.NotifyAll(ctx, tx, ChannelCompute, ids)
}

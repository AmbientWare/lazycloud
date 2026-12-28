package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

// ContainerPurpose says who decides a container exists.
type ContainerPurpose string

const (
	// PurposeServe containers are the ones planning counts for a release.
	PurposeServe ContainerPurpose = "serve"
	// PurposeInstance containers were started on request (Pod.create,
	// Sandbox.create) and stop once idle.
	PurposeInstance ContainerPurpose = "instance"
	// PurposeShell containers idle for shells and stop when the last one
	// closes.
	PurposeShell ContainerPurpose = "shell"
)

const (
	shellKeepWarm = 30 * time.Second
	podWakeWindow = 15 * time.Minute
	idleBatch     = 200
	// LeaseTTL is how long a connection keeps a container active without a
	// renewal; holders renew well within it.
	LeaseTTL = 30 * time.Second
)

// Grant refuses a calling container the release with spec, whose image was
// built with buildSecrets.
type Grant func(spec apitypes.WorkloadSpec, buildSecrets []string) error

// InstanceRequest starts an instance: of release, or of the release of the
// memory snapshot it restores.
type InstanceRequest struct {
	Release  *uuid.UUID
	Snapshot *uuid.UUID
	Command  []string
	// KeepWarm is the idle seconds it stops after, -1 for never; nil uses
	// the release's.
	KeepWarm *int
	Shell    bool
	// CreatedBy is the function container that asked for the instance
	// through the container API; only it may drive the instance there.
	CreatedBy *ContainerID
	Grant     Grant
}

// Instance is a container started on request, as its caller sees it.
type Instance struct {
	ID       ContainerID
	Release  uuid.UUID
	App      string
	Name     string
	Kind     apitypes.WorkloadKind
	State    ContainerState
	Purpose  ContainerPurpose
	KeepWarm *int
	// ExpiresAt is when the instance stops unless it is used again; nil
	// with no timeout or while its pod's scale holds it.
	ExpiresAt   *time.Time
	StopReason  *StopReason
	ExitMessage *string
	ExitCode    *int
	CreatedAt   time.Time
	ReadyAt     *time.Time
	Host        *uuid.UUID
	// Ports are the ports exposed through the edge: the release's and those
	// exposed since.
	Ports []int
	Spec  apitypes.WorkloadSpec
}

// CreateInstance admits and records a pending instance, which placement
// starts like any container.
func (e *Execution) CreateInstance(ctx context.Context, workspace identity.WorkspaceID, req InstanceRequest) (Instance, error) {
	var id uuid.UUID
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		release := req.Release
		var processor cpu.Processor
		if req.Snapshot != nil {
			snap, err := q.SnapshotOfWorkspace(ctx, SnapshotOfWorkspaceParams{ID: *req.Snapshot, WorkspaceID: uuid.UUID(workspace)})
			if errors.Is(err, pgx.ErrNoRows) {
				return apitypes.Missing(ErrNotFound, "snapshot %s", *req.Snapshot)
			}
			if err != nil {
				return fmt.Errorf("read snapshot: %w", err)
			}
			if snap.State != string(apitypes.MemorySnapshotStateAvailable) {
				return &apitypes.Error{Code: apitypes.Conflict, Message: "the memory snapshot is not available"}
			}
			if release != nil && *release != snap.ReleaseID {
				return apitypes.Invalid("the snapshot belongs to another release")
			}
			release, processor = &snap.ReleaseID, cpu.Processor(snap.Processor)
		}
		if release == nil {
			return apitypes.Invalid("a container needs a release_id or a snapshot_id")
		}
		row, err := q.InstanceRelease(ctx, InstanceReleaseParams{ReleaseID: *release, WorkspaceID: uuid.UUID(workspace)})
		if errors.Is(err, pgx.ErrNoRows) {
			return apitypes.Missing(ErrNotFound, "release %s", *release)
		}
		if err != nil {
			return fmt.Errorf("read release: %w", err)
		}
		switch {
		case row.AppState == "paused":
			return appPaused(row.AppName)
		case !row.Live:
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the workload is deleted"}
		}
		spec := row.Spec
		if req.Grant != nil {
			if err := req.Grant(spec, row.BuildSecrets); err != nil {
				return err
			}
		}
		if err := HoldWorkspaceImages(ctx, tx, workspace, spec); err != nil {
			return err
		}
		if err := compute.CheckMachineRuns(ctx, tx, uuid.UUID(workspace), spec); err != nil {
			return err
		}
		if err := compute.CheckMachineRestores(ctx, tx, uuid.UUID(workspace), spec, processor); err != nil {
			return err
		}
		if req.Snapshot != nil && DockerEnabled(spec) {
			return apitypes.Invalid("a snapshot of a container with docker cannot be restored: %s", DockerNotCheckpointable)
		}
		params, err := instanceParams(workspace, row, spec, req)
		if err != nil {
			return err
		}
		if req.CreatedBy != nil {
			params.CreatedByContainer = new(uuid.UUID(*req.CreatedBy))
		}
		admit := billing.DeclaredBy(&spec.Resources, spec.Placement, spec.Autoscaler).Request(uuid.UUID(workspace))
		admit.Start, admit.Cold = 1, true
		grant, err := billing.Admit(ctx, tx, admit)
		if err != nil {
			return fmt.Errorf("admit instance: %w", err)
		}
		if grant.Start == 0 {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the account's plan allows no more containers now"}
		}
		params.Traceparent = telemetry.StoredTraceParent(ctx)
		inserted, err := q.InsertInstance(ctx, params)
		if err != nil {
			return fmt.Errorf("insert instance: %w", err)
		}
		id = inserted.ID
		return database.Notify(ctx, tx, database.ChannelExecution, release.String())
	})
	if err != nil {
		return Instance{}, fmt.Errorf("create instance: %w", err)
	}
	return e.Instance(ctx, workspace, ContainerID(id))
}

func instanceParams(workspace identity.WorkspaceID, row InstanceReleaseRow, spec apitypes.WorkloadSpec, req InstanceRequest) (InsertInstanceParams, error) {
	kind := apitypes.WorkloadKind(row.Kind)
	pod := kind == apitypes.WorkloadKindPod || kind == apitypes.WorkloadKindSandbox
	if !req.Shell && !pod {
		return InsertInstanceParams{}, apitypes.Invalid("a %s takes no containers of its own; start a shell instead", kind)
	}
	if len(req.Command) > 0 && (req.Shell || !pod) {
		return InsertInstanceParams{}, apitypes.Invalid("only a pod or sandbox container takes a command")
	}
	if req.Shell && req.Snapshot != nil {
		return InsertInstanceParams{}, apitypes.Invalid("a shell container does not restore a snapshot")
	}
	if spec.Pod != nil && spec.Pod.Kind == apitypes.PodKindDevbox {
		return InsertInstanceParams{}, apitypes.Invalid("a devbox runs one container; connect to it instead")
	}
	declared := billing.DeclaredBy(&spec.Resources, spec.Placement, spec.Autoscaler)
	params := InsertInstanceParams{
		WorkspaceID: uuid.UUID(workspace), ReleaseID: row.ID,
		CpuMillis: cpu.Millis(spec.Resources.CpuMillis), MemoryBytes: int64(spec.Resources.MemoryMib)<<20 + mountReserve(row.Mounters),
		GpuCount:  arith.ClampInt32(declared.GPUs),
		RateClass: string(billing.RateClassFor(declared.Pinned, preemptible(spec))),
		Purpose:   string(PurposeInstance), Command: req.Command, SnapshotID: req.Snapshot,
		AllowList: []string{}, ExposedPorts: []int32{},
	}
	if req.Shell {
		params.Purpose = string(PurposeShell)
		params.KeepWarmSeconds = new(int32(shellKeepWarm.Seconds()))
		return params, nil
	}
	keepWarm := pick.Or(spec.KeepWarmSeconds, 600)
	if req.KeepWarm != nil {
		keepWarm = *req.KeepWarm
	}
	if err := CheckKeepWarm(keepWarm); err != nil {
		return InsertInstanceParams{}, err
	}
	params.KeepWarmSeconds = idleLimit(keepWarm)
	if p := spec.Pod; p != nil {
		params.BlockNetwork = p.BlockNetwork != nil && *p.BlockNetwork
		if p.AllowList != nil {
			params.AllowList = *p.AllowList
		}
	}
	return params, nil
}

// Instance reads a container of the workspace as an instance.
func (e *Execution) Instance(ctx context.Context, workspace identity.WorkspaceID, id ContainerID) (Instance, error) {
	row, err := e.queries.InstanceView(ctx, InstanceViewParams{ID: uuid.UUID(id), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Instance{}, apitypes.Missing(ErrNotFound, "container %s", id)
	}
	if err != nil {
		return Instance{}, fmt.Errorf("read instance: %w", err)
	}
	out := Instance{
		ID: ContainerID(row.ID), Release: row.ReleaseID, App: row.AppName, Name: row.WorkloadName,
		Kind: apitypes.WorkloadKind(row.Kind), State: ContainerState(row.State), Purpose: ContainerPurpose(row.Purpose),
		KeepWarm: database.IntOf(row.KeepWarmSeconds), ExitMessage: row.ExitMessage,
		ExitCode: database.IntOf(row.ExitCode), CreatedAt: row.CreatedAt, ReadyAt: row.ReadyAt, Host: row.HostID,
		ExpiresAt: idleStop(row.KeepWarmSeconds, row.ActiveUntil, row.Held),
	}
	if row.StopReason != nil {
		reason := StopReason(*row.StopReason)
		out.StopReason = &reason
	}
	out.Spec = row.Spec
	out.Ports = exposedPorts(out.Spec, row.ExposedPorts)
	return out, nil
}

func exposedPorts(spec apitypes.WorkloadSpec, extra []int32) []int {
	var ports []int
	seen := map[int]bool{}
	add := func(p int) {
		if !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	for _, p := range PodPorts(spec) {
		add(p)
	}
	for _, p := range extra {
		add(int(p))
	}
	return ports
}

// PodPorts are the ports a pod or sandbox release declares, by name order.
func PodPorts(spec apitypes.WorkloadSpec) []int {
	if spec.Pod == nil || spec.Pod.Ports == nil {
		return nil
	}
	names := make([]string, 0, len(*spec.Pod.Ports))
	for name := range *spec.Pod.Ports {
		names = append(names, name)
	}
	slices.Sort(names)
	ports := make([]int, 0, len(names))
	for _, name := range names {
		ports = append(ports, (*spec.Pod.Ports)[name])
	}
	return ports
}

func preemptible(spec apitypes.WorkloadSpec) bool {
	p := spec.Placement
	return p == nil || p.Preemptible == nil || *p.Preemptible
}

// HoldContainers keeps containers active for holder: open connections
// renew this well within LeaseTTL.
func (e *Execution) HoldContainers(ctx context.Context, holder uuid.UUID, containers []ContainerID) error {
	if len(containers) == 0 {
		return nil
	}
	if err := e.queries.UpsertContainerLeases(ctx, UpsertContainerLeasesParams{
		ContainerIds: database.IDs[uuid.UUID](containers), HolderID: holder, TtlSeconds: LeaseTTL.Seconds(),
	}); err != nil {
		return fmt.Errorf("hold containers: %w", err)
	}
	return nil
}

// ReleaseContainers ends holder's connections to containers. A shell
// container drains once its last connection ends; any other stays active
// for its keep-warm window from now.
func (e *Execution) ReleaseContainers(ctx context.Context, holder uuid.UUID, containers []ContainerID) error {
	if len(containers) == 0 {
		return nil
	}
	ids := database.IDs[uuid.UUID](containers)
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		if err := q.LockShellContainers(ctx, ids); err != nil {
			return fmt.Errorf("lock shell containers: %w", err)
		}
		if err := q.UpsertContainerLeases(ctx, UpsertContainerLeasesParams{HolderID: holder, ContainerIds: ids, TtlSeconds: 0}); err != nil {
			return fmt.Errorf("end leases: %w", err)
		}
		rows, err := q.DrainClosedShells(ctx, ids)
		if err != nil {
			return fmt.Errorf("drain closed shells: %w", err)
		}
		drained := make([]drainedContainer, 0, len(rows))
		for _, row := range rows {
			drained = append(drained, drainedContainer{id: row.ID, host: row.HostID})
		}
		return notifyHosts(ctx, tx, drained)
	})
	if err != nil {
		return fmt.Errorf("release containers: %w", err)
	}
	return nil
}

// Touch records a call on the container as activity.
func (e *Execution) Touch(ctx context.Context, container ContainerID) error {
	if err := e.queries.TouchContainer(ctx, uuid.UUID(container)); err != nil {
		return fmt.Errorf("touch container: %w", err)
	}
	return nil
}

type Caller string

const (
	CallerUser      Caller = "user"
	CallerDatabases Caller = "databases"
)

func admitCaller(ctx context.Context, q *Queries, caller Caller, workspace identity.WorkspaceID, container ContainerID) error {
	system, err := q.ContainerSystem(ctx, ContainerSystemParams{ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read container owner: %w", err)
	}
	return caller.admits(system)
}

func (c Caller) admits(system bool) error {
	switch {
	case c == CallerDatabases && !system:
		return ErrNotFound
	case c != CallerDatabases && system:
		return ErrSystemContainer
	}
	return nil
}

const noIdleLimit = -1

func CheckKeepWarm(seconds int) error {
	if seconds > 0 || seconds == noIdleLimit {
		return nil
	}
	return apitypes.Invalid("keep_warm must be above zero, or -1 to stay up until it is stopped, not %d", seconds)
}

func idleLimit(seconds int) *int32 {
	if seconds == noIdleLimit {
		return nil
	}
	return new(arith.ClampInt32(seconds))
}

type KeepWarm struct {
	Seconds   int
	ExpiresAt *time.Time
}

func (e *Execution) SetKeepWarm(ctx context.Context, caller Caller, workspace identity.WorkspaceID, container ContainerID, seconds int) (KeepWarm, error) {
	if err := CheckKeepWarm(seconds); err != nil {
		return KeepWarm{}, err
	}
	if err := admitCaller(ctx, e.queries, caller, workspace, container); err != nil {
		return KeepWarm{}, err
	}
	row, err := e.queries.SetContainerKeepWarm(ctx, SetContainerKeepWarmParams{
		KeepWarmSeconds: idleLimit(seconds), ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		if _, getErr := e.Instance(ctx, workspace, container); getErr != nil {
			return KeepWarm{}, getErr
		}
		return KeepWarm{}, ErrContainerStopped
	}
	if err != nil {
		return KeepWarm{}, fmt.Errorf("set keep warm: %w", err)
	}
	out := KeepWarm{Seconds: noIdleLimit, ExpiresAt: row.ActiveUntil}
	if row.KeepWarmSeconds != nil {
		out.Seconds = int(*row.KeepWarmSeconds)
	}
	return out, nil
}

// NetworkPolicy is a container's outbound traffic limit.
type NetworkPolicy struct {
	Block bool
	Allow []string
}

// MaxAllowList bounds a network policy's CIDR ranges.
const MaxAllowList = 10

// ParseNetworkPolicy validates and normalizes an allow list.
func ParseNetworkPolicy(block bool, allow []string) (NetworkPolicy, error) {
	if len(allow) > MaxAllowList {
		return NetworkPolicy{}, apitypes.Invalid("allow_list takes at most %d CIDR ranges", MaxAllowList)
	}
	out := NetworkPolicy{Block: block, Allow: make([]string, 0, len(allow))}
	for _, entry := range allow {
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			addr, addrErr := netip.ParseAddr(entry)
			if addrErr != nil {
				return NetworkPolicy{}, apitypes.Invalid("allow_list entry %q is not an IP address or CIDR range", entry)
			}
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		out.Allow = append(out.Allow, prefix.Masked().String())
	}
	return out, nil
}

// SetNetwork replaces a live container's outbound policy and wakes its
// host, which applies it.
func (e *Execution) SetNetwork(ctx context.Context, listener *database.Listener, caller Caller, workspace identity.WorkspaceID, container ContainerID, policy NetworkPolicy) (NetworkPolicy, error) {
	if err := admitCaller(ctx, e.queries, caller, workspace, container); err != nil {
		return NetworkPolicy{}, err
	}
	var out NetworkPolicy
	var placed bool
	var version int32
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		row, err := e.queries.WithTx(tx).SetContainerNetwork(ctx, SetContainerNetworkParams{
			BlockNetwork: policy.Block, AllowList: policy.Allow, ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return &apitypes.Error{Code: apitypes.Conflict, Message: "the container has stopped or does not exist"}
		}
		if err != nil {
			return fmt.Errorf("set network: %w", err)
		}
		out = NetworkPolicy{Block: row.BlockNetwork, Allow: row.AllowList}
		placed, version = row.HostID != nil, row.NetworkVersion
		if !placed {
			return nil
		}
		return database.Notify(ctx, tx, database.ChannelHost, row.HostID.String())
	})
	if err != nil {
		return NetworkPolicy{}, fmt.Errorf("set network policy: %w", err)
	}
	if placed {
		if err := e.waitNetwork(ctx, listener, container, version); err != nil {
			return NetworkPolicy{}, err
		}
	}
	return out, nil
}

// NetworkApplyTimeout bounds the wait for a host to apply a policy change,
// inside the clients' 30-second request timeout.
const NetworkApplyTimeout = 25 * time.Second

func (e *Execution) waitNetwork(ctx context.Context, listener *database.Listener, container ContainerID, version int32) error {
	refused, done, err := rereadOnWake(ctx, listener, database.ChannelContainerOp, []string{container.String()}, deadlineIn(NetworkApplyTimeout),
		func() (reading[error], error) {
			recheck := new(time.Now().Add(2 * time.Second))
			row, err := e.queries.ContainerNetworkApplied(ctx, uuid.UUID(container))
			switch {
			case err != nil:
				return reading[error]{}, fmt.Errorf("read applied network policy: %w", err)
			case row.NetworkAppliedVersion == version && row.NetworkError != nil:
				return reading[error]{result: &apitypes.Error{Code: apitypes.Unavailable, Message: "the machine could not apply the network policy, and the container keeps its previous one: " + *row.NetworkError}, done: true}, nil
			case row.NetworkAppliedVersion >= version:
				return reading[error]{done: true}, nil
			case ContainerState(row.State) == ContainerStopped:
				return reading[error]{result: &apitypes.Error{Code: apitypes.Conflict, Message: "the container stopped"}, done: true}, nil
			}
			return reading[error]{recheckAt: recheck}, nil
		})
	switch {
	case err != nil:
		return err
	case !done:
		return &apitypes.Error{Code: apitypes.Unavailable, Message: fmt.Sprintf("the machine did not confirm the network policy within %s; it still applies it", NetworkApplyTimeout)}
	}
	return refused
}

// NetworkApplied records the newest policy version a host applied to a
// container it holds, or failed to apply, and wakes its waiters.
func (e *Execution) NetworkApplied(ctx context.Context, host compute.HostID, container ContainerID, version int32, failure string) error {
	var reason *string
	if failure != "" {
		reason = &failure
	}
	return pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		_, err := e.queries.WithTx(tx).RecordNetworkApplied(ctx, RecordNetworkAppliedParams{
			Version: version, Error: reason, ID: uuid.UUID(container), HostID: host.Ref(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("record applied network policy: %w", err)
		}
		return database.Notify(ctx, tx, database.ChannelContainerOp, container.String())
	})
}

// Network reads a container's outbound policy.
func (e *Execution) Network(ctx context.Context, workspace identity.WorkspaceID, container ContainerID) (NetworkPolicy, error) {
	row, err := e.queries.ContainerNetwork(ctx, ContainerNetworkParams{ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return NetworkPolicy{}, apitypes.Missing(ErrNotFound, "container %s", container)
	}
	if err != nil {
		return NetworkPolicy{}, fmt.Errorf("read network: %w", err)
	}
	return NetworkPolicy{Block: row.BlockNetwork, Allow: row.AllowList}, nil
}

// ExposePort makes a live container answer HTTP on port through the edge.
func (e *Execution) ExposePort(ctx context.Context, caller Caller, workspace identity.WorkspaceID, container ContainerID, port int) error {
	if err := admitCaller(ctx, e.queries, caller, workspace, container); err != nil {
		return err
	}
	_, err := e.queries.ExposePort(ctx, ExposePortParams{Port: arith.ClampInt32(port), ID: uuid.UUID(container), WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return &apitypes.Error{Code: apitypes.Conflict, Message: "the container has stopped or does not exist"}
	}
	if err != nil {
		return fmt.Errorf("expose port: %w", err)
	}
	return nil
}

// ContainerRoute is what reaching a live container needs.
type ContainerRoute struct {
	ID            ContainerID
	Host          *uuid.UUID
	State         ContainerState
	Purpose       ContainerPurpose
	Workspace     identity.WorkspaceID
	WorkspaceName string
	App           string
	AppID         uuid.UUID
	Workload      uuid.UUID
	Kind          apitypes.WorkloadKind
	Ports         []int
	Spec          apitypes.WorkloadSpec
	// CreatedBy is the function container that started the instance.
	CreatedBy *ContainerID
	System    bool
}

// Route reads what reaching a container needs, in any workspace; callers
// authorize the workspace.
func (e *Execution) Route(ctx context.Context, container ContainerID) (ContainerRoute, error) {
	route, _, err := e.route(ctx, container)
	return route, err
}

func (e *Execution) RouteFor(ctx context.Context, caller Caller, workspace identity.WorkspaceID, container ContainerID) (ContainerRoute, error) {
	route, system, err := e.route(ctx, container)
	if err != nil {
		return ContainerRoute{}, err
	}
	if route.Workspace != workspace {
		return ContainerRoute{}, apitypes.Missing(ErrNotFound, "container %s", container)
	}
	return route, caller.admits(system)
}

func (e *Execution) route(ctx context.Context, container ContainerID) (ContainerRoute, bool, error) {
	row, err := e.queries.ContainerRoute(ctx, uuid.UUID(container))
	if errors.Is(err, pgx.ErrNoRows) {
		return ContainerRoute{}, false, apitypes.Missing(ErrNotFound, "container %s", container)
	}
	if err != nil {
		return ContainerRoute{}, false, fmt.Errorf("read container route: %w", err)
	}
	out := ContainerRoute{
		ID: ContainerID(row.ID), Host: row.HostID, State: ContainerState(row.State), Purpose: ContainerPurpose(row.Purpose),
		Workspace: identity.WorkspaceID(row.WorkspaceID), WorkspaceName: row.WorkspaceName, App: row.AppName,
		AppID: row.AppID, Workload: row.WorkloadID, Kind: apitypes.WorkloadKind(row.Kind),
	}
	if row.CreatedByContainer != nil {
		by := ContainerID(*row.CreatedByContainer)
		out.CreatedBy = &by
	}
	out.Spec = row.Spec
	out.Ports = exposedPorts(out.Spec, row.ExposedPorts)
	return out, row.System, nil
}

// PodRoute is a pod or sandbox release as routing to it sees it.
type PodRoute struct {
	Release       uuid.UUID
	AppID         uuid.UUID
	Workload      uuid.UUID
	Kind          apitypes.WorkloadKind
	Workspace     identity.WorkspaceID
	WorkspaceName string
	App           string
	// Refusal is why the pod takes no connections; nil while it does.
	Refusal error
	Spec    apitypes.WorkloadSpec
}

// PodRelease reads a pod or sandbox release for routing; ErrNotFound for
// any other release.
func (e *Execution) PodRelease(ctx context.Context, release uuid.UUID) (PodRoute, error) {
	row, err := e.queries.PodRelease(ctx, release)
	if errors.Is(err, pgx.ErrNoRows) {
		return PodRoute{}, ErrNotFound
	}
	if err != nil {
		return PodRoute{}, fmt.Errorf("read pod release: %w", err)
	}
	out := PodRoute{
		Release: row.ID, AppID: row.AppID, Workload: row.WorkloadID, Kind: apitypes.WorkloadKind(row.Kind),
		Workspace: identity.WorkspaceID(row.WorkspaceID), WorkspaceName: row.WorkspaceName, App: row.AppName,
		Refusal: Refusal(row.AppName, row.Name, row.AppState, row.DesiredState),
	}
	out.Spec = row.Spec
	return out, nil
}

// StopIdle drains idle instances and shell containers, and forgets leases
// no window needs any more and edge demand long expired. Hosts stop the
// drained containers.
func (e *Execution) StopIdle(ctx context.Context, logger *slog.Logger) error {
	var drained []drainedContainer
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		q := e.queries.WithTx(tx)
		rows, err := q.DrainIdleInstances(ctx, idleBatch)
		if err != nil {
			return fmt.Errorf("drain idle instances: %w", err)
		}
		drained = drained[:0]
		for _, row := range rows {
			drained = append(drained, drainedContainer{id: row.ID, host: row.HostID})
		}
		if _, err := q.StopUnservedPendingInstances(ctx); err != nil {
			return fmt.Errorf("stop pending instances of stopped workloads: %w", err)
		}
		unserved, err := q.DrainUnservedInstances(ctx)
		if err != nil {
			return fmt.Errorf("drain instances of stopped workloads: %w", err)
		}
		for _, row := range unserved {
			drained = append(drained, drainedContainer{id: row.ID, host: row.HostID})
		}
		return notifyHosts(ctx, tx, drained)
	})
	if err != nil {
		return fmt.Errorf("stop idle instances: %w", err)
	}
	for _, c := range drained {
		logger.InfoContext(ctx, "idle instance draining", "container_id", c.id, "host_id", c.host)
	}
	if err := e.queries.DeleteOldContainerLeases(ctx); err != nil {
		return fmt.Errorf("delete old leases: %w", err)
	}
	if err := e.queries.DeleteExpiredEndpointLoads(ctx); err != nil {
		return fmt.Errorf("delete expired endpoint loads: %w", err)
	}
	return nil
}

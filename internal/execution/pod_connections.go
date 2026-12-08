package execution

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const internalDomain = "internal"

const lastPodIndex = 1<<17 - 2

// ErrNetworkLimited refuses a pod connection from a container whose
// outbound network is blocked or limited to an allow list.
var ErrNetworkLimited error = &apitypes.Error{
	Code: apitypes.Forbidden, Message: "a container with a limited network reaches no pods by name",
}

var ErrPodAliasTaken error = &apitypes.Error{Code: apitypes.Conflict, Message: "the internal name belongs to another pod of the workspace"}

// ErrPodAddressesExhausted refuses a deploy or resume that would give a
// pod an address after its workspace has used every one. Addresses are
// never reused, so the count is of pods the workspace ever had.
var ErrPodAddressesExhausted error = &apitypes.Error{
	Code: apitypes.LimitReached, Message: fmt.Sprintf("the workspace has had %d pods, which uses every internal pod address", lastPodIndex),
}

func podAddress(index int32) netip.Addr {
	base := hostproto.PodAddresses().Addr().As4()
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], binary.BigEndian.Uint32(base[:])+uint32(index)) //nolint:gosec // the table bounds index to 1..lastPodIndex
	return netip.AddrFrom4(out)
}

func podIndex(address netip.Addr) (int32, bool) {
	if !address.Is4() || !hostproto.PodAddresses().Contains(address) {
		return 0, false
	}
	base, at := hostproto.PodAddresses().Addr().As4(), address.As4()
	return int32(binary.BigEndian.Uint32(at[:]) - binary.BigEndian.Uint32(base[:])), true //nolint:gosec // within a /15
}

// InternalNetwork is containers of a host in one workspace and the pods of
// that workspace they reach by name.
type InternalNetwork struct {
	Workspace  identity.WorkspaceID
	Containers []ContainerID
	Pods       []InternalPod
}

// InternalPod is a deployed pod as its workspace's containers reach it.
type InternalPod struct {
	// Name is <pod>.<app>.internal in lower case.
	Name    string
	Address netip.Addr
}

var internalLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?$`)

// InternalName is the name the containers of a workspace reach an app's pod
// by, or false when either label cannot be part of a name.
func InternalName(app, pod string) (string, bool) {
	app, pod = strings.ToLower(app), strings.ToLower(pod)
	if !internalLabel.MatchString(app) || !internalLabel.MatchString(pod) {
		return "", false
	}
	return pod + "." + app + "." + internalDomain, true
}

// PodsChanged gives the workspace's new pods their addresses and wakes
// every host that runs a container of the workspace to name its pods
// again. Callers run it in the transaction that deploys, stops, resumes or
// deletes a pod or its app.
func PodsChanged(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID) error {
	q := New(tx)
	// The lock makes concurrent deploys of one workspace take different
	// indexes.
	if err := q.LockPodAddresses(ctx, uuid.UUID(workspace)); err != nil {
		return fmt.Errorf("lock pod addresses: %w", err)
	}
	unassigned, err := q.AssignPodAddresses(ctx, AssignPodAddressesParams{WorkspaceID: uuid.UUID(workspace), LastIndex: lastPodIndex})
	if err != nil {
		return fmt.Errorf("assign pod addresses: %w", err)
	}
	if unassigned > 0 {
		return ErrPodAddressesExhausted
	}
	return notifyPodNames(ctx, tx, q, workspace)
}

func notifyPodNames(ctx context.Context, tx pgx.Tx, q *Queries, workspace identity.WorkspaceID) error {
	hosts, err := q.HostsOfWorkspace(ctx, uuid.UUID(workspace))
	if err != nil {
		return fmt.Errorf("list the workspace's hosts: %w", err)
	}
	for _, host := range hosts {
		if err := database.Notify(ctx, tx, database.ChannelPodNames, host.String()); err != nil {
			return err
		}
	}
	return nil
}

// AllocatePodAlias runs in the transaction that creates workload's owner
// row. An alias whose pod was deleted goes to workload at the address it
// had, so an address is still never given to another name.
func AllocatePodAlias(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, alias string, workload uuid.UUID) error {
	if !internalLabel.MatchString(alias) {
		return apitypes.Invalid("%q cannot be part of an internal name", alias)
	}
	q := New(tx)
	// The lock makes an alias and the pods deployed beside it in one
	// workspace take different indexes, and makes two allocations of one
	// alias see each other.
	if err := q.LockPodAddresses(ctx, uuid.UUID(workspace)); err != nil {
		return fmt.Errorf("lock pod addresses: %w", err)
	}
	held, err := q.PodAlias(ctx, PodAliasParams{WorkspaceID: uuid.UUID(workspace), Alias: alias})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		index, err := q.NextPodIndex(ctx, uuid.UUID(workspace))
		if err != nil {
			return fmt.Errorf("read the next pod index: %w", err)
		}
		if index > lastPodIndex {
			return ErrPodAddressesExhausted
		}
		n, err := q.InsertPodAlias(ctx, InsertPodAliasParams{WorkspaceID: uuid.UUID(workspace), Index: index, Alias: alias, WorkloadID: workload})
		if err != nil {
			return fmt.Errorf("insert pod alias %s: %w", alias, err)
		}
		if n == 0 {
			return fmt.Errorf("allocate pod alias %s: workload %s is not a pod of a system app of the workspace", alias, workload)
		}
	case err != nil:
		return fmt.Errorf("read pod alias %s: %w", alias, err)
	case held.WorkloadID == workload:
	case held.Live:
		return ErrPodAliasTaken
	default:
		if err := pointPodAlias(ctx, q, workspace, alias, workload); err != nil {
			return err
		}
	}
	return notifyPodNames(ctx, tx, q, workspace)
}

// RepointPodAlias runs in the transaction that changes which pod the
// alias's owner routes to: a connection opened after it commits reaches
// workload, and open ones stay where they are.
func RepointPodAlias(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, alias string, workload uuid.UUID) error {
	q := New(tx)
	// The lock orders a repoint after the allocation of its alias.
	if err := q.LockPodAddresses(ctx, uuid.UUID(workspace)); err != nil {
		return fmt.Errorf("lock pod addresses: %w", err)
	}
	if _, err := q.PodAlias(ctx, PodAliasParams{WorkspaceID: uuid.UUID(workspace), Alias: alias}); errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("repoint pod alias %s: %w", alias, ErrNotFound)
	} else if err != nil {
		return fmt.Errorf("read pod alias %s: %w", alias, err)
	}
	if err := pointPodAlias(ctx, q, workspace, alias, workload); err != nil {
		return err
	}
	return notifyPodNames(ctx, tx, q, workspace)
}

func pointPodAlias(ctx context.Context, q *Queries, workspace identity.WorkspaceID, alias string, workload uuid.UUID) error {
	n, err := q.MovePodAlias(ctx, MovePodAliasParams{WorkspaceID: uuid.UUID(workspace), Alias: alias, WorkloadID: workload})
	if err != nil {
		return fmt.Errorf("point pod alias %s: %w", alias, err)
	}
	if n == 0 {
		return fmt.Errorf("point pod alias %s: workload %s is not a pod of the alias's system app in the workspace", alias, workload)
	}
	return nil
}

// PublishPodAlias runs in the transaction of the alias's owner and gives
// the alias an address outside the workspace: the id it answers under on
// the TCP edge, which a published alias keeps.
func PublishPodAlias(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, alias string) (uuid.UUID, error) {
	id, err := New(tx).PublishPodAlias(ctx, PublishPodAliasParams{WorkspaceID: uuid.UUID(workspace), Alias: alias})
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("publish pod alias %s: %w", alias, ErrNotFound)
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("publish pod alias %s: %w", alias, err)
	}
	return id, nil
}

// UnpublishPodAlias runs in the transaction of the alias's owner. The id
// the alias answered under reaches nothing again: publishing the alias
// later gives it another.
func UnpublishPodAlias(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, alias string) error {
	if err := New(tx).UnpublishPodAlias(ctx, UnpublishPodAliasParams{WorkspaceID: uuid.UUID(workspace), Alias: alias}); err != nil {
		return fmt.Errorf("unpublish pod alias %s: %w", alias, err)
	}
	return nil
}

// PublishedPod returns the active release of the pod that the alias
// published under id routes to now: ErrNotFound when no alias is published
// under it or its pod takes no connections.
func (e *Execution) PublishedPod(ctx context.Context, id uuid.UUID) (PodRoute, error) {
	row, err := e.queries.PublishedPod(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return PodRoute{}, ErrNotFound
	}
	if err != nil {
		return PodRoute{}, fmt.Errorf("read published pod: %w", err)
	}
	return PodRoute{
		Release: row.ReleaseID, Workload: row.WorkloadID,
		Workspace: identity.WorkspaceID(row.WorkspaceID), Accepting: true, Spec: row.Spec,
	}, nil
}

// InternalNetworks lists the host's live containers that may reach pods
// with the pods each reaches. A workspace's containers reach its pods and
// its aliases; a database node's container reaches the aliases of its own
// cluster and nothing else, so it is a network of its own. A pod is left
// out when its name cannot be a host name or when another pod of the
// workspace has the same name in lower case; the second result names those.
func (e *Execution) InternalNetworks(ctx context.Context, host compute.HostID) ([]InternalNetwork, []string, error) {
	dialers, err := e.queries.PodDialers(ctx, host.Ref())
	if err != nil {
		return nil, nil, fmt.Errorf("list pod dialers: %w", err)
	}
	var out []InternalNetwork
	var clusters []*uuid.UUID
	var workspaces []uuid.UUID
	networksOf := map[uuid.UUID][]int{}
	for _, row := range dialers {
		if !row.ReachesPods && row.Cluster == nil {
			continue
		}
		last := len(out) - 1
		if last < 0 || uuid.UUID(out[last].Workspace) != row.WorkspaceID || !sameCluster(clusters[last], row.Cluster) {
			if len(networksOf[row.WorkspaceID]) == 0 {
				workspaces = append(workspaces, row.WorkspaceID)
			}
			out, clusters = append(out, InternalNetwork{Workspace: identity.WorkspaceID(row.WorkspaceID)}), append(clusters, row.Cluster)
			last++
			networksOf[row.WorkspaceID] = append(networksOf[row.WorkspaceID], last)
		}
		out[last].Containers = append(out[last].Containers, ContainerID(row.ID))
	}
	if len(out) == 0 {
		return nil, nil, nil
	}
	pods, err := e.queries.InternalPods(ctx, workspaces)
	if err != nil {
		return nil, nil, fmt.Errorf("list internal pods: %w", err)
	}
	type key struct {
		workspace uuid.UUID
		name      string
	}
	named := map[key]int{}
	for _, row := range pods {
		if name, ok := InternalName(row.App, row.Name); ok {
			named[key{row.WorkspaceID, name}]++
		}
	}
	var unnamed []string
	for _, row := range pods {
		name, ok := InternalName(row.App, row.Name)
		if !ok || named[key{row.WorkspaceID, name}] > 1 {
			unnamed = append(unnamed, row.Name+"."+row.App)
			continue
		}
		for _, n := range networksOf[row.WorkspaceID] {
			if clusters[n] == nil || sameCluster(clusters[n], row.Cluster) {
				out[n].Pods = append(out[n].Pods, InternalPod{Name: name, Address: podAddress(row.Index)})
			}
		}
	}
	return out, unnamed, nil
}

func sameCluster(a, b *uuid.UUID) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// PodConnection authorizes a connection from a live container of host to
// the pod that has address in the container's workspace and returns that
// pod's active release, which for an alias is the pod it routes to now:
// ErrNotFound when the host runs no such container or the workspace has no
// pod there that takes connections, another workspace's pod included, and
// ErrNetworkLimited when the container may not reach that pod.
func (e *Execution) PodConnection(ctx context.Context, host compute.HostID, container ContainerID, address netip.Addr) (PodRoute, error) {
	index, ok := podIndex(address)
	if !ok {
		return PodRoute{}, ErrNotFound
	}
	row, err := e.queries.PodConnection(ctx, PodConnectionParams{ID: uuid.UUID(container), HostID: host.Ref(), Index: index})
	if errors.Is(err, pgx.ErrNoRows) {
		return PodRoute{}, ErrNotFound
	}
	if err != nil {
		return PodRoute{}, fmt.Errorf("read pod connection: %w", err)
	}
	if !row.ReachesPods {
		return PodRoute{}, ErrNetworkLimited
	}
	return PodRoute{
		Release: row.ReleaseID, Workload: row.WorkloadID,
		Workspace: identity.WorkspaceID(row.WorkspaceID), Accepting: true, Spec: row.Spec,
	}, nil
}

// PodEndpoint is where a host's agent accepts pod connections.
type PodEndpoint struct {
	// Address is host:port.
	Address string
	// Certificate is the certificate the agent presents, in DER.
	Certificate []byte
}

// PodEndpoint returns where the agent of host to accepts pod connections
// from host from; false when it accepts none or the two share no network:
// they are in different regions or accounts, or one is a joined machine.
func (e *Execution) PodEndpoint(ctx context.Context, from, to compute.HostID) (PodEndpoint, bool, error) {
	row, err := e.queries.PodEndpoint(ctx, PodEndpointParams{FromHost: uuid.UUID(from), ToHost: uuid.UUID(to)})
	if errors.Is(err, pgx.ErrNoRows) {
		return PodEndpoint{}, false, nil
	}
	if err != nil {
		return PodEndpoint{}, false, fmt.Errorf("read pod endpoint: %w", err)
	}
	return PodEndpoint{Address: row.PodAddress, Certificate: row.PodCertificate}, true, nil
}

// HoldPodConnections keeps in use exactly the containers of host that it
// reports open pod connections to, until its next report or LeaseTTL.
func (e *Execution) HoldPodConnections(ctx context.Context, host compute.HostID, containers []ContainerID) error {
	ids := database.IDs[uuid.UUID](containers)
	if err := e.queries.EndPodConnections(ctx, EndPodConnectionsParams{HostID: uuid.UUID(host), ContainerIds: ids}); err != nil {
		return fmt.Errorf("end pod connection holds: %w", err)
	}
	if len(ids) == 0 {
		return nil
	}
	if err := e.queries.HoldPodConnections(ctx, HoldPodConnectionsParams{
		ContainerIds: ids, HostID: uuid.UUID(host), TtlSeconds: LeaseTTL.Seconds(),
	}); err != nil {
		return fmt.Errorf("hold pod connections: %w", err)
	}
	return nil
}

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

// InternalNetwork is the pods of one workspace and the containers of a host
// that reach them by name.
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

// InternalNetworks lists, by workspace, the host's live containers that may
// reach pods and the pods of their workspace that take connections. A pod
// is left out when its name cannot be a host name or when another pod of
// the workspace has the same name in lower case; the second result names
// those.
func (e *Execution) InternalNetworks(ctx context.Context, host compute.HostID) ([]InternalNetwork, []string, error) {
	dialers, err := e.queries.PodDialers(ctx, host.Ref())
	if err != nil {
		return nil, nil, fmt.Errorf("list pod dialers: %w", err)
	}
	var out []InternalNetwork
	var workspaces []uuid.UUID
	for _, row := range dialers {
		if !row.ReachesPods {
			continue
		}
		if len(out) == 0 || uuid.UUID(out[len(out)-1].Workspace) != row.WorkspaceID {
			out = append(out, InternalNetwork{Workspace: identity.WorkspaceID(row.WorkspaceID)})
			workspaces = append(workspaces, row.WorkspaceID)
		}
		last := &out[len(out)-1]
		last.Containers = append(last.Containers, ContainerID(row.ID))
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
	at := 0
	for _, row := range pods {
		for uuid.UUID(out[at].Workspace) != row.WorkspaceID {
			at++
		}
		name, ok := InternalName(row.App, row.Name)
		if !ok || named[key{row.WorkspaceID, name}] > 1 {
			unnamed = append(unnamed, row.Name+"."+row.App)
			continue
		}
		out[at].Pods = append(out[at].Pods, InternalPod{Name: name, Address: podAddress(row.Index)})
	}
	return out, unnamed, nil
}

// PodConnection authorizes a connection from a live container of host to
// the pod that has address in the container's workspace and returns that
// pod's active release: ErrNotFound when the host runs no such container
// or the workspace has no pod there that takes connections, another
// workspace's pod included, and ErrNetworkLimited when the container may
// reach no pods.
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

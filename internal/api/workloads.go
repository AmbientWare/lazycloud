package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

func (s *server) workloadOut(ctx context.Context, ws identity.Workspace, w control.DeployedWorkload) (apitypes.Workload, error) {
	out := w.Workload
	if out.ReleaseId == nil {
		return out, nil
	}
	switch out.Kind {
	case apitypes.WorkloadKindFunction, apitypes.WorkloadKindEndpoint, apitypes.WorkloadKindWeb:
		out.Url, _ = s.invokeURLs(ws, out.App, w.Spec)
	case apitypes.WorkloadKindPod:
		if err := s.describePod(ctx, &out, w.Spec); err != nil {
			return apitypes.Workload{}, err
		}
	case apitypes.WorkloadKindSandbox:
	}
	return out, nil
}

func (s *server) describePod(ctx context.Context, d *apitypes.Workload, spec apitypes.WorkloadSpec) error {
	role := apitypes.PodRolePod
	if spec.Pod != nil && spec.Pod.Kind == apitypes.PodKindDevbox {
		role = apitypes.PodRoleDevbox
	}
	d.Role = &role
	if url := s.owners.Edge.PodURL(*d.ReleaseId, spec); url != "" {
		d.Url = &url
	}
	replicas, err := s.owners.Execution.PodReplicas(ctx, d.Id)
	if err != nil {
		return err
	}
	scaling := apitypes.Scaling{MaxContainers: 1}
	if spec.Autoscaler != nil && spec.Autoscaler.MaxContainers != nil {
		scaling.MaxContainers = *spec.Autoscaler.MaxContainers
	}
	if spec.KeepWarmSeconds != nil && *spec.KeepWarmSeconds == -1 {
		scaling.MinContainers = 1
	}
	if replicas != nil {
		scaling = apitypes.Scaling{MinContainers: *replicas, MaxContainers: *replicas}
	}
	d.Scaling = &scaling
	return nil
}

func (s *server) ScaleWorkload(ctx context.Context, req ScaleWorkloadRequestObject) (ScaleWorkloadResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Execution.ScalePod(ctx, ws.ID, uuid.UUID(id), req.Body.Containers); err != nil {
		return nil, err
	}
	w, err := s.readWorkload(ctx, ws, id)
	if err != nil {
		return nil, err
	}
	return ScaleWorkload200JSONResponse(w), nil
}

func (s *server) findDevbox(ctx context.Context, app, name string) (identity.Workspace, control.WorkloadID, apitypes.Devbox, error) {
	ws, id, err := s.findWorkload(ctx, app, apitypes.WorkloadKindPod, name)
	if err != nil {
		return ws, id, apitypes.Devbox{}, err
	}
	box, err := s.devbox(ctx, ws, uuid.UUID(id))
	return ws, id, box, err
}

func (s *server) devbox(ctx context.Context, ws identity.Workspace, deployment uuid.UUID) (apitypes.Devbox, error) {
	var disk *apitypes.Disk
	saving := func(spec apitypes.WorkloadSpec) (bool, error) {
		d, err := s.rootDisk(ctx, ws.ID, spec)
		disk = d
		return d != nil && d.Status == apitypes.Saving, err
	}
	view, err := s.owners.Execution.PodView(ctx, ws.ID, deployment, saving)
	if err != nil {
		return apitypes.Devbox{}, err
	}
	if view.Spec.Pod == nil || view.Spec.Pod.Kind != apitypes.PodKindDevbox {
		return apitypes.Devbox{}, apitypes.Missing(execution.ErrNotFound, "devbox %s", deployment)
	}
	if disk == nil {
		if disk, err = s.rootDisk(ctx, ws.ID, view.Spec); err != nil {
			return apitypes.Devbox{}, err
		}
	}
	command := "lazycloud ssh " + view.Name
	if view.Ambiguous {
		command += " --app " + view.App
	}
	out := apitypes.Devbox{
		WorkloadId: view.Workload, Name: view.Name, App: view.App, SshCommand: command,
		SshHost: execution.SSHAlias(ws.Name, view.App, view.Name), Phase: view.Phase,
		OpenConnections: view.Connections, IdleDeadline: view.IdleDeadline, Resources: &view.Spec.Resources,
		ContainerId: (*uuid.UUID)(view.Container), FailedContainerId: (*uuid.UUID)(view.Failed),
	}
	if view.Reason != "" {
		out.PhaseReason = &view.Reason
	}
	switch view.Phase {
	case apitypes.DevboxPhaseRunning:
		out.State = apitypes.DevboxStateRunning
	case apitypes.DevboxPhaseQueued, apitypes.DevboxPhasePullingImage, apitypes.DevboxPhaseRestoringDisk, apitypes.DevboxPhaseStarting:
		out.State = apitypes.DevboxStateStarting
	case apitypes.DevboxPhaseStopped, apitypes.DevboxPhaseStopping, apitypes.DevboxPhaseFailed:
		out.State = apitypes.DevboxStateStopped
	}
	if disk != nil {
		out.Disk = &apitypes.DevboxDisk{
			Name: disk.Name, SizeBytes: disk.SizeBytes, StoredBytes: disk.StoredBytes, Generation: disk.Generation, Status: disk.Status,
			Failure: disk.Failure,
		}
	}
	return out, nil
}

func (s *server) rootDisk(ctx context.Context, ws identity.WorkspaceID, spec apitypes.WorkloadSpec) (*apitypes.Disk, error) {
	if spec.Disks == nil {
		return nil, nil // A pod without disks has no root disk.
	}
	for _, d := range *spec.Disks {
		if d.MountPath != "/" {
			continue
		}
		disk, err := s.owners.Storage.GetDisk(ctx, ws, d.Name)
		if errors.Is(err, storage.ErrNotFound) {
			return nil, nil // The disk is created on first start.
		}
		if err != nil {
			return nil, err
		}
		return &disk, nil
	}
	return nil, nil // A pod without a root disk.
}

func (s *server) GetDevbox(ctx context.Context, req GetDevboxRequestObject) (GetDevboxResponseObject, error) {
	_, _, box, err := s.findDevbox(ctx, req.App, req.Name)
	if err != nil {
		return nil, err
	}
	return GetDevbox200JSONResponse(box), nil
}

func (s *server) StartDevbox(ctx context.Context, req StartDevboxRequestObject) (StartDevboxResponseObject, error) {
	ws, id, _, err := s.findDevbox(ctx, req.App, req.Name)
	if err != nil {
		return nil, err
	}
	if _, err := s.owners.Control.StartWorkload(ctx, execution.CallerUser, ws.ID, id, nil); err != nil {
		return nil, err
	}
	held, err := s.owners.Execution.WakePod(ctx, ws.ID, uuid.UUID(id))
	if err != nil {
		return nil, err
	}
	if held != nil {
		return nil, &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("%s failed to start: %s", req.Name, held.Message)}
	}
	out, err := s.devbox(ctx, ws, uuid.UUID(id))
	if err != nil {
		return nil, err
	}
	return StartDevbox200JSONResponse(out), nil
}

func (s *server) StopDevbox(ctx context.Context, req StopDevboxRequestObject) (StopDevboxResponseObject, error) {
	ws, id, _, err := s.findDevbox(ctx, req.App, req.Name)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Execution.ParkPod(ctx, ws.ID, uuid.UUID(id)); err != nil {
		return nil, err
	}
	out, err := s.devbox(ctx, ws, uuid.UUID(id))
	if err != nil {
		return nil, err
	}
	return StopDevbox200JSONResponse(out), nil
}

func (s *server) instanceOut(i execution.Instance) apitypes.Instance {
	out := apitypes.Instance{
		Id: uuid.UUID(i.ID), ReleaseId: i.Release, App: i.App, Name: i.Name, Kind: i.Kind,
		State: apitypes.ContainerState(i.State), ExitMessage: i.ExitMessage, ExitCode: i.ExitCode,
		CreatedAt: i.CreatedAt, ReadyAt: i.ReadyAt, ExpiresAt: i.ExpiresAt,
		KeepWarmSeconds: pick.Or(i.KeepWarm, -1),
	}
	if len(i.Ports) > 0 {
		url := s.owners.Edge.ContainerPortURL(uuid.UUID(i.ID), i.Ports[0])
		out.Url = &url
	}
	if i.StopReason != nil {
		r := apitypes.StopReason(*i.StopReason)
		out.StopReason = &r
	}
	return out
}

func (s *server) CreateInstance(ctx context.Context, req CreateInstanceRequestObject) (CreateInstanceResponseObject, error) {
	ws := workspaceFrom(ctx)
	b := req.Body
	in := execution.InstanceRequest{Release: b.ReleaseId, Snapshot: b.SnapshotId, KeepWarm: b.KeepWarmSeconds, Shell: pick.Value(b.Shell)}
	if p, ok := containerFrom(ctx); ok {
		if in.Shell || in.Snapshot != nil {
			return nil, errFromContainer
		}
		in.Grant = func(spec apitypes.WorkloadSpec, buildSecrets []string) error {
			return specGranted(p, spec, buildSecrets)
		}
		in.CreatedBy = new(execution.ContainerID(p.Container))
	}
	if b.Command != nil {
		in.Command = *b.Command
	}
	i, err := s.owners.Execution.CreateInstance(ctx, ws.ID, in)
	if err != nil {
		return nil, err
	}
	return CreateInstance201JSONResponse(s.instanceOut(i)), nil
}

var errStillStarting error = &apitypes.Error{Code: apitypes.Unavailable, Message: "the container is still starting"}

func (s *server) ConnectContainer(ctx context.Context, req ConnectContainerRequestObject) (ConnectContainerResponseObject, error) {
	ws := workspaceFrom(ctx)
	deadline := time.Now().Add(waitFor(ctx, req.Params.WaitSeconds))
	wake, cancel := s.owners.Listener.Subscribe(database.ChannelContainerOp, req.Container.String())
	defer cancel()
	for {
		i, err := s.owners.Execution.Instance(ctx, ws.ID, execution.ContainerID(req.Container))
		if err != nil {
			return nil, err
		}
		if _, err := s.userContainer(ctx, i.ID); err != nil {
			return nil, err
		}
		switch i.State {
		case execution.ContainerReady:
			if err := s.owners.Execution.Touch(ctx, i.ID); err != nil {
				return nil, err
			}
			return ConnectContainer200JSONResponse(s.instanceOut(i)), nil
		case execution.ContainerStopped, execution.ContainerDraining:
			return nil, notReady(i.State)
		case execution.ContainerPending, execution.ContainerStarting:
		}
		if !time.Now().Before(deadline) {
			return nil, errStillStarting
		}
		select {
		case <-ctx.Done():
			return nil, errStillStarting
		case <-wake:
		case <-time.After(min(containerWaitBackstop, time.Until(deadline))):
		}
	}
}

func (s *server) ListSandboxes(ctx context.Context, req ListSandboxesRequestObject) (ListSandboxesResponseObject, error) {
	ws := workspaceFrom(ctx)
	page, err := s.owners.Execution.ListSandboxes(ctx, ws.ID, execution.SandboxFilter{App: req.Params.App, Search: req.Params.Search},
		pick.Or(req.Params.Limit, defaultLimit), pick.Value(req.Params.Cursor))
	if err != nil {
		return nil, err
	}
	return ListSandboxes200JSONResponse{Sandboxes: page.Sandboxes, NextCursor: pick.NilIfZero(page.Next)}, nil
}

func (s *server) GetSandboxStats(ctx context.Context, req GetSandboxStatsRequestObject) (GetSandboxStatsResponseObject, error) {
	ws := workspaceFrom(ctx)
	stats, err := s.owners.Execution.SandboxStats(ctx, ws.ID, req.Params.App)
	if err != nil {
		return nil, err
	}
	return GetSandboxStats200JSONResponse(stats), nil
}

func (s *server) CreateSshCertificate(ctx context.Context, req CreateSshCertificateRequestObject) (CreateSshCertificateResponseObject, error) {
	ws := workspaceFrom(ctx)
	p, _ := principalFrom(ctx)
	holder := "user:" + uuid.UUID(p.User).String()
	if p.Token != nil {
		holder = "token:" + uuid.UUID(*p.Token).String()
	}
	cert, err := s.owners.SSH.Sign(ctx, ws.ID, holder, strings.TrimSpace(req.Body.PublicKey))
	if err != nil {
		return nil, err
	}
	return CreateSshCertificate201JSONResponse{Certificate: cert.Line, Principal: execution.SSHPrincipal, ExpiresAt: cert.ExpiresAt}, nil
}

func (s *server) ListSshHosts(ctx context.Context, req ListSshHostsRequestObject) (ListSshHostsResponseObject, error) {
	ws := workspaceFrom(ctx)
	hosts, next, err := s.owners.SSH.Hosts(ctx, ws, execution.SSHHostFilter{App: req.Params.App, Pod: req.Params.Pod, Role: req.Params.Role},
		pick.Value(req.Params.Cursor), pick.Or(req.Params.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	out := ListSshHosts200JSONResponse{Hosts: make([]apitypes.SshHost, len(hosts)), NextCursor: pick.NilIfZero(next)}
	for n, h := range hosts {
		out.Hosts[n] = apitypes.SshHost{App: h.App, Pod: h.Pod, Role: h.Role, WorkloadId: h.Workload, Alias: h.Alias, HostPublicKey: h.PublicKey}
	}
	return out, nil
}

func (s *server) SetContainerKeepWarm(ctx context.Context, req SetContainerKeepWarmRequestObject) (SetContainerKeepWarmResponseObject, error) {
	ws := workspaceFrom(ctx)
	kept, err := s.owners.Execution.SetKeepWarm(ctx, execution.CallerUser, ws.ID, execution.ContainerID(req.Container), req.Body.KeepWarmSeconds)
	if err != nil {
		return nil, err
	}
	return SetContainerKeepWarm200JSONResponse{KeepWarmSeconds: kept.Seconds, ExpiresAt: kept.ExpiresAt}, nil
}

func (s *server) GetContainerNetwork(ctx context.Context, req GetContainerNetworkRequestObject) (GetContainerNetworkResponseObject, error) {
	ws := workspaceFrom(ctx)
	p, err := s.owners.Execution.Network(ctx, ws.ID, execution.ContainerID(req.Container))
	if err != nil {
		return nil, err
	}
	return GetContainerNetwork200JSONResponse{BlockNetwork: p.Block, AllowList: p.Allow}, nil
}

func (s *server) SetContainerNetwork(ctx context.Context, req SetContainerNetworkRequestObject) (SetContainerNetworkResponseObject, error) {
	ws := workspaceFrom(ctx)
	policy, err := execution.ParseNetworkPolicy(req.Body.BlockNetwork, req.Body.AllowList)
	if err != nil {
		return nil, err
	}
	p, err := s.owners.Execution.SetNetwork(ctx, s.owners.Listener, execution.CallerUser, ws.ID, execution.ContainerID(req.Container), policy)
	if err != nil {
		return nil, err
	}
	return SetContainerNetwork200JSONResponse{BlockNetwork: p.Block, AllowList: p.Allow}, nil
}

func (s *server) ListContainerPorts(ctx context.Context, req ListContainerPortsRequestObject) (ListContainerPortsResponseObject, error) {
	ws := workspaceFrom(ctx)
	i, err := s.owners.Execution.Instance(ctx, ws.ID, execution.ContainerID(req.Container))
	if err != nil {
		return nil, err
	}
	if _, err := s.userContainer(ctx, i.ID); err != nil {
		return nil, err
	}
	out := ListContainerPorts200JSONResponse{Ports: make([]apitypes.ContainerPort, len(i.Ports))}
	for n, port := range i.Ports {
		out.Ports[n] = apitypes.ContainerPort{Port: port, Url: s.owners.Edge.ContainerPortURL(uuid.UUID(i.ID), port)}
	}
	return out, nil
}

func (s *server) ExposeContainerPort(ctx context.Context, req ExposeContainerPortRequestObject) (ExposeContainerPortResponseObject, error) {
	ws := workspaceFrom(ctx)
	container := execution.ContainerID(req.Container)
	if _, err := s.userContainer(ctx, container); err != nil {
		return nil, err
	}
	if err := s.owners.Execution.ExposePort(ctx, execution.CallerUser, ws.ID, container, req.Body.Port); err != nil {
		return nil, err
	}
	if err := s.owners.Execution.Touch(ctx, container); err != nil {
		return nil, err
	}
	return ExposeContainerPort200JSONResponse{Port: req.Body.Port, Url: s.owners.Edge.ContainerPortURL(req.Container, req.Body.Port)}, nil
}

func (s *server) SnapshotContainer(ctx context.Context, req SnapshotContainerRequestObject) (SnapshotContainerResponseObject, error) {
	ws := workspaceFrom(ctx)
	var id *uuid.UUID
	if req.Body != nil {
		id = req.Body.SnapshotId
	}
	snap, err := s.owners.Execution.CreateSnapshot(ctx, execution.CallerUser, ws.ID, execution.ContainerID(req.Container), id)
	if err != nil {
		return nil, err
	}
	return SnapshotContainer201JSONResponse(memorySnapshotOut(snap)), nil
}

func (s *server) GetMemorySnapshot(ctx context.Context, req GetMemorySnapshotRequestObject) (GetMemorySnapshotResponseObject, error) {
	ws := workspaceFrom(ctx)
	snap, err := s.owners.Execution.WaitSnapshot(ctx, s.owners.Listener, ws.ID, req.Snapshot, waitFor(ctx, req.Params.WaitSeconds))
	if err != nil {
		return nil, err
	}
	return GetMemorySnapshot200JSONResponse(memorySnapshotOut(snap)), nil
}

func memorySnapshotOut(s execution.Snapshot) apitypes.MemorySnapshot {
	return apitypes.MemorySnapshot{
		Id: s.ID, ContainerId: s.Container, ReleaseId: s.Release, State: s.State, Failure: s.Failure,
		SizeBytes: s.SizeBytes, CreatedAt: s.CreatedAt,
	}
}

func (s *server) DeleteMemorySnapshot(ctx context.Context, req DeleteMemorySnapshotRequestObject) (DeleteMemorySnapshotResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.owners.Execution.DeleteSnapshot(ctx, ws.ID, req.Snapshot); err != nil {
		return nil, err
	}
	return DeleteMemorySnapshot204Response{}, nil
}

func (s *server) CreateFilesystemImage(ctx context.Context, req CreateFilesystemImageRequestObject) (CreateFilesystemImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	id, err := s.owners.Execution.CreateFilesystemImage(ctx, execution.CallerUser, ws.ID, execution.ContainerID(req.Container))
	if err != nil {
		return nil, err
	}
	return CreateFilesystemImage201JSONResponse{Id: id, State: apitypes.FilesystemImageStatePublishing}, nil
}

func (s *server) GetFilesystemImage(ctx context.Context, req GetFilesystemImageRequestObject) (GetFilesystemImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	image, err := s.owners.Execution.WaitFilesystemImage(ctx, s.owners.Listener, ws.ID, req.FilesystemImage, waitFor(ctx, req.Params.WaitSeconds))
	if err != nil {
		return nil, err
	}
	return GetFilesystemImage200JSONResponse{Id: image.ID, State: image.State, ImageId: image.ImageID, Failure: image.Failure}, nil
}

var errFromContainer error = &apitypes.Error{Code: apitypes.Forbidden, Message: "this operation is not available from inside a container"}

func ownsInstance(ctx context.Context, created *execution.ContainerID) error {
	p, ok := containerFrom(ctx)
	if !ok {
		return nil
	}
	if created == nil || uuid.UUID(*created) != p.Container {
		return errFromContainer
	}
	return nil
}

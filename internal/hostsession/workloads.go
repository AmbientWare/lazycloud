package hostsession

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func (s *Server) podWorkload(ctx context.Context, start execution.StartCommand) (*hostproto.PodWorkload, error) {
	spec := start.Spec
	out := &hostproto.PodWorkload{
		Network: &hostproto.NetworkPolicy{Block: start.Network.Block, Allow: start.Network.Allow},
	}
	if start.Purpose == execution.PurposeShell {
		out.Idle = true
		return out, nil
	}
	p := spec.Pod
	if p == nil {
		return nil, fmt.Errorf("container %s of a %s has no pod definition", start.Container, start.Kind)
	}
	out.Command = start.Command
	if len(out.Command) == 0 && p.Command != nil {
		out.Command = *p.Command
	}
	out.Devbox = p.Kind == apitypes.PodKindDevbox
	out.Idle = out.Devbox && len(out.Command) == 0
	out.Ports = readinessPorts(p.Kind, spec)
	if h := p.HealthCheck; h != nil && h.Port != nil {
		out.Health = &hostproto.HealthCheck{Path: h.Path, Port: arith.ClampInt32(*h.Port)}
	}
	if isDatabase(spec) {
		engine, err := databaseRuntimeOf(start)
		if err != nil {
			return nil, err
		}
		out.Database = true
		out.DatabaseNode = &hostproto.DatabaseNode{Status: engine.Status, Apply: engine.Apply, EngineUid: engine.EngineUID, PlatformUid: engine.PlatformUID}
		out.StopSignal = engine.StopSignal
		out.StopGraceSeconds = int32(execution.DatabaseStopGrace.Seconds())
		out.Health = &hostproto.HealthCheck{
			Command: engine.Probe, IntervalSeconds: int32(databaseProbeInterval.Seconds()), Failures: databaseProbeFailures,
		}
	}
	if execution.ServesSSH(spec) {
		if s.config.SSH == nil {
			return nil, errors.New("this server holds no SSH keys")
		}
		hostKey, _, err := s.config.SSH.HostKey(ctx, start.Workload)
		if err != nil {
			return nil, err
		}
		_, authority, err := s.config.SSH.Authority(ctx, start.Workspace)
		if err != nil {
			return nil, err
		}
		out.Ssh = &hostproto.SshServer{HostKey: hostKey, UserAuthority: authority}
	}
	return out, nil
}

const (
	databaseProbeInterval = 2 * time.Second
	databaseProbeFailures = 15
)

type databaseSpecError struct{ reason string }

func (e *databaseSpecError) Error() string { return e.reason }

func isDatabase(spec apitypes.WorkloadSpec) bool {
	return spec.Pod != nil && spec.Pod.Kind == apitypes.PodKindDatabase
}

func databaseStartRefusal(start execution.StartCommand) error {
	row := start.Database
	switch {
	case row == nil && !isDatabase(start.Spec):
		return nil
	case row == nil:
		return &databaseSpecError{reason: "the release runs a database engine and its workload belongs to no database"}
	case !isDatabase(start.Spec) || start.Spec.Pod.Database == nil:
		return &databaseSpecError{reason: "the workload belongs to a database and its release names no engine"}
	}
	spec := start.Spec.Pod.Database
	switch {
	case spec.Engine != row.Engine:
		return &databaseSpecError{reason: fmt.Sprintf("the database's release names the engine %q and the database is %q", spec.Engine, row.Engine)}
	case spec.Durable && !row.HasVolume:
		return &databaseSpecError{reason: "the database's release is durable and the database has no volume"}
	case !spec.Durable && row.HasVolume:
		return &databaseSpecError{reason: "the database's release keeps no data and the database has a volume"}
	}
	return nil
}

func databaseRuntimeOf(start execution.StartCommand) (databases.Runtime, error) {
	if err := databaseStartRefusal(start); err != nil {
		return databases.Runtime{}, err
	}
	spec := start.Spec
	ports := execution.PodPorts(spec)
	if len(ports) == 0 {
		return databases.Runtime{}, &databaseSpecError{reason: "the database's release names no port its engine listens on"}
	}
	runtime, err := databases.RuntimeOf(spec.Pod.Database.Engine, start.Database.MajorVersion, ports[0], start.Database.EngineUID)
	switch {
	case errors.Is(err, databases.ErrNoEngineImage):
		return databases.Runtime{}, &databaseSpecError{reason: fmt.Sprintf(
			"the platform no longer runs %s %d, so the database cannot start", spec.Pod.Database.Engine, start.Database.MajorVersion)}
	case err != nil:
		return databases.Runtime{}, &databaseSpecError{reason: fmt.Sprintf("the database's release names the engine %q, which the platform does not run", spec.Pod.Database.Engine)}
	}
	return runtime, nil
}

func readinessPorts(kind apitypes.PodKind, spec apitypes.WorkloadSpec) []int32 {
	readyOnceCommandStarts := kind == apitypes.PodKindSandbox
	if readyOnceCommandStarts {
		return nil
	}
	var ports []int32
	for _, port := range execution.PodPorts(spec) {
		ports = append(ports, arith.ClampInt32(port))
	}
	return ports
}

func (s *Server) restoreOut(ctx context.Context, container execution.ContainerID) (*hostproto.SnapshotRestore, error) {
	restore, err := s.execution.RestoreFor(ctx, container)
	if err != nil || restore == nil {
		return nil, err
	}
	url, err := s.storage.SnapshotDownloadURL(ctx, restore.Workspace, restore.Snapshot)
	if err != nil {
		return nil, err
	}
	return &hostproto.SnapshotRestore{
		SnapshotId: restore.Snapshot.String(), Url: url, Sha256: restore.SHA256, Automatic: restore.Automatic,
	}, nil
}

func disksOut(spec apitypes.WorkloadSpec) []*hostproto.DiskAttachment {
	if spec.Disks == nil {
		return nil
	}
	out := make([]*hostproto.DiskAttachment, len(*spec.Disks))
	for n, d := range *spec.Disks {
		out[n] = &hostproto.DiskAttachment{Name: d.Name, MountPath: d.MountPath}
	}
	return out
}

func (sess *session) syncWorkloads(ctx context.Context, commands execution.HostCommands, derived map[string]bool) error {
	for _, snap := range commands.Snapshot {
		id := "snapshot:" + snap.Snapshot.String()
		derived[id] = true
		if sess.sent[id] {
			continue
		}
		url, err := sess.server.storage.SnapshotUploadURL(ctx, snap.Workspace, snap.Snapshot)
		if err != nil {
			return sess.server.grpcError(ctx, err)
		}
		msg := &hostproto.SnapshotContainer{
			ContainerId: snap.Container.String(), SnapshotId: snap.Snapshot.String(), UploadUrl: url,
			Deadline: timestamppb.New(snap.Deadline), Traceparent: snap.Traceparent,
		}
		if r := snap.Ready; r != nil {
			msg.Ready = &hostproto.ReadinessProbe{
				Path: *r.ReadinessPath, Port: arith.ClampInt32(*r.ReadinessPort),
				TimeoutSeconds:  arith.ClampInt32(pick.Or(r.ReadinessTimeoutSeconds, 600)),
				IntervalSeconds: pick.Or(r.ReadinessIntervalSeconds, 1),
			}
		}
		if err := sess.send(&hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Snapshot{Snapshot: msg}}); err != nil {
			return err
		}
	}
	for _, pub := range commands.Publish {
		id := "publish:" + pub.Request.String()
		derived[id] = true
		if sess.sent[id] || sess.server.images == nil {
			continue
		}
		repository, insecure, auth, err := sess.server.images.FilesystemTarget(ctx, pub.Workspace, pub.Deadline)
		if err != nil {
			return err
		}
		msg := &hostproto.PublishFilesystem{
			ContainerId: pub.Container.String(), RequestId: pub.Request.String(), Repository: repository,
			InsecureRegistry: insecure, RegistryAuth: registryAuthOut(auth), Deadline: timestamppb.New(pub.Deadline),
		}
		if err := sess.send(&hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_PublishFilesystem{PublishFilesystem: msg}}); err != nil {
			return err
		}
	}
	for _, n := range commands.Network {
		id := "network:" + n.Container.String() + ":" + strconv.Itoa(n.Version)
		derived[id] = true
		if sess.sent[id] {
			continue
		}
		msg := &hostproto.UpdateNetwork{
			ContainerId: n.Container.String(), Policy: &hostproto.NetworkPolicy{Block: n.Policy.Block, Allow: n.Policy.Allow},
			Version: arith.ClampInt32(n.Version),
		}
		if err := sess.send(&hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Network{Network: msg}}); err != nil {
			return err
		}
		sess.namesStale = true
	}
	for _, change := range commands.Changes {
		id := "changes:" + change.Container.String() + ":" + change.Changes.String()
		derived[id] = true
		if sess.sent[id] {
			continue
		}
		source, err := sess.server.storage.HostSource(ctx, change.Workspace, change.Source)
		if err != nil {
			return sess.server.grpcError(ctx, err)
		}
		changes, err := sess.server.storage.HostSource(ctx, change.Workspace, change.Changes)
		if err != nil {
			return sess.server.grpcError(ctx, err)
		}
		msg := &hostproto.UpdateWorkspace{
			ContainerId: change.Container.String(), Source: source, Changes: changes, Runtime: string(change.Runtime),
		}
		if err := sess.send(&hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Workspace{Workspace: msg}}); err != nil {
			return err
		}
	}
	return nil
}

// CompleteSnapshot records how a host's snapshot ended.
func (s *Server) CompleteSnapshot(ctx context.Context, req *hostproto.CompleteSnapshotRequest) (*hostproto.CompleteSnapshotResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	snapshot, err := uuid.Parse(req.GetSnapshotId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "snapshot_id is not a UUID")
	}
	outcome := execution.SnapshotOutcome{
		Snapshot: snapshot, Container: container, SizeBytes: req.GetSizeBytes(), SHA256: req.GetSha256(),
		Failure: req.GetFailure(),
	}
	if outcome.Failure == "" && (outcome.SizeBytes <= 0 || !hostproto.IsSHA256(outcome.SHA256)) {
		return nil, status.Error(codes.InvalidArgument, "a stored snapshot needs its size and sha256")
	}
	err = s.execution.CompleteSnapshot(ctx, hostFrom(ctx), outcome)
	if errors.Is(err, execution.ErrStaleSnapshot) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, s.grpcError(ctx, err)
	}
	return &hostproto.CompleteSnapshotResponse{}, nil
}

// CompleteFilesystemImage records how a host's filesystem publish ended and
// registers the published image.
func (s *Server) CompleteFilesystemImage(ctx context.Context, req *hostproto.CompleteFilesystemImageRequest) (*hostproto.CompleteFilesystemImageResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	request, err := uuid.Parse(req.GetRequestId())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "request_id is not a UUID")
	}
	failure := req.GetFailure()
	if failure == "" && req.GetReference() == "" {
		return nil, status.Error(codes.InvalidArgument, "a published image needs its reference")
	}
	route, err := s.execution.Route(ctx, container)
	if err != nil {
		return nil, s.grpcError(ctx, err)
	}
	python := route.Spec.Image.PythonVersion
	architecture := req.GetArchitecture()
	if architecture == "" {
		architecture = "amd64"
	}
	err = s.execution.FinishFilesystemImage(ctx, hostFrom(ctx), container, request, failure, func(ws identity.WorkspaceID) (string, error) {
		repository := s.images.FilesystemRepository(ws)
		digest, ok := strings.CutPrefix(req.GetReference(), repository+"@")
		if !ok || imagefs.Digest(digest).Check() != nil {
			return "", fmt.Errorf("the host reported %q, not an image in %s", req.GetReference(), repository)
		}
		return s.images.RegisterFilesystem(ctx, ws, req.GetReference(), architecture, python)
	})
	if errors.Is(err, execution.ErrStaleSnapshot) {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return nil, s.grpcError(ctx, err)
	}
	return &hostproto.CompleteFilesystemImageResponse{}, nil
}

func (sess *session) syncInternal(ctx context.Context) error {
	if !sess.namesStale {
		return nil
	}
	networks, unnamed, err := sess.server.execution.InternalNetworks(ctx, sess.host)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	if len(unnamed) > 0 {
		sess.server.logger.WarnContext(ctx, "pods got no internal name: the name is no host name, or two pods share it in lower case",
			"host_id", sess.host.String(), "pods", unnamed)
	}
	current := &hostproto.InternalNetworks{TicketKey: sess.server.config.PodTicketKey}
	for _, network := range networks {
		out := &hostproto.InternalNetwork{}
		for _, container := range network.Containers {
			out.ContainerIds = append(out.ContainerIds, container.String())
		}
		for _, pod := range network.Pods {
			out.Pods = append(out.Pods, &hostproto.InternalPod{Name: pod.Name, Address: pod.Address.String()})
		}
		current.Networks = append(current.Networks, out)
	}
	sess.namesStale = false
	if sess.names != nil && proto.Equal(sess.names, current) {
		return nil
	}
	if err := sess.stream.Send(&hostproto.ServerMessage{Body: &hostproto.ServerMessage_InternalNetworks{InternalNetworks: current}}); err != nil {
		return fmt.Errorf("send internal networks: %w", err)
	}
	sess.names = current
	return nil
}

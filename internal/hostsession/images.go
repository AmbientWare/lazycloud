package hostsession

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

var errImageUnpinned = errors.New("the image has no pinned reference")

const maxBuildLogLine = 16 << 10

type pullKey struct {
	workspace     identity.WorkspaceID
	id, reference string
	managedPython string
	engine        string
}

func managedPullKey(python string) pullKey { return pullKey{managedPython: python} }

type pulled struct {
	pull images.Pull
	err  error
}

func (sess *session) imagePull(ctx context.Context, cache *syncCache, start execution.StartCommand) (images.Pull, error) {
	workspace, workload := start.Workspace, start.Spec
	spec := workload.Image
	key := managedPullKey(string(pick.Value(spec.PythonVersion)))
	switch {
	case isDatabase(workload):
		engine, err := databaseRuntimeOf(start)
		if err != nil {
			return images.Pull{}, err
		}
		key = pullKey{engine: engine.Image}
	case spec.ImageId != nil:
		key = pullKey{workspace: workspace, id: *spec.ImageId, reference: pick.Value(spec.Reference)}
	}
	if p, ok := cache.pulls[key]; ok {
		return p.pull, p.err
	}
	var p pulled
	switch {
	case key.engine != "":
		p.pull, p.err = sess.server.images.PlatformImagePull(ctx, sess.host, key.engine)
	case spec.ImageId == nil:
		p.pull, p.err = sess.server.images.ManagedPull(ctx, sess.host, key.managedPython)
	case spec.Reference == nil:
		p.err = fmt.Errorf("release names image %s: %w", key.id, errImageUnpinned)
	default:
		if p.err = sess.server.images.CheckRuns(ctx, sess.host, key.id); p.err == nil {
			p.pull, p.err = sess.server.images.ConvertedPull(ctx, workspace, key.id, key.reference)
		}
	}
	cache.pulls[key] = p
	return p.pull, p.err
}

func registryAuthOut(auth *images.Auth) *hostproto.RegistryAuth {
	if auth == nil {
		return nil
	}
	return &hostproto.RegistryAuth{Username: auth.Username, Password: auth.Password, IdentityToken: auth.IdentityToken}
}

func (sess *session) syncBuilds(ctx context.Context, cache *syncCache, derived map[string]bool) error {
	starts, err := sess.server.execution.BuildStarts(ctx, sess.host)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	for _, start := range starts {
		id := "start:" + start.Container.String()
		derived[id] = true
		if sess.sent[id] {
			continue
		}
		msg, err := sess.server.buildStartMessage(ctx, sess.host, id, start)
		var converting *images.PlatformWaitError
		if errors.As(err, &converting) {
			derived[id] = false
			sess.awaitPlatform(cache, converting.Reference, converting.Architecture, start.Traceparent) //nolint:contextcheck // Conversions run under the server's lifetime.
			continue
		}
		if errors.Is(err, images.ErrStaleBuild) {
			continue
		}
		if err != nil {
			return sess.server.grpcError(ctx, err)
		}
		if err := sess.send(msg); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) buildStartMessage(ctx context.Context, host compute.HostID, id string, start execution.BuildStart) (*hostproto.ServerMessage, error) {
	command, err := s.images.BuildCommandOf(ctx, host, start)
	if err != nil {
		return nil, err
	}
	build := &hostproto.ImageBuild{
		BuildId:          command.Build.String(),
		Attempt:          arith.ClampInt32(command.Attempt),
		Dockerfile:       command.Dockerfile,
		Platform:         command.Platform,
		PushRepository:   command.PushRepository,
		CacheRef:         command.CacheRef,
		InsecureRegistry: command.Insecure,
		RegistryAuth:     map[string]*hostproto.RegistryAuth{},
		Deadline:         timestamppb.New(command.Deadline),
		Secrets:          command.Secrets,
	}
	if command.CacheWorkspace != nil {
		build.CacheWorkspaceId = command.CacheWorkspace.String()
	}
	for host, auth := range command.Auth {
		build.RegistryAuth[host] = registryAuthOut(&auth)
	}
	if command.Context != nil {
		var digest storage.Digest
		copy(digest[:], command.Context)
		var err error
		if build.Context, err = s.storage.HostSource(ctx, command.Workspace, digest); err != nil {
			return nil, err
		}
	}
	reserved, memory, memoryLimit := s.images.BuildResources()
	ctx, span := telemetry.StartIn(ctx, s.tracer, start.Traceparent, "hostsession.start_build", trace.WithAttributes(
		telemetry.Container(start.Container.String()), telemetry.Host(host.String()), attribute.String(telemetry.AttrBuild, command.Build.String())))
	span.End()
	return &hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_Start{Start: &hostproto.StartContainer{
		ContainerId: start.Container.String(),
		Traceparent: telemetry.TraceParentOf(ctx),
		Resources: &hostproto.Resources{
			CpuMillis: int64(reserved), MemoryBytes: memory, MemoryLimitBytes: memoryLimit,
			GpuCount: arith.ClampInt32(command.GPUs),
		},
		Build: build,
	}}}, nil
}

// CompleteImageBuild records a build container's outcome.
func (s *Server) CompleteImageBuild(ctx context.Context, req *hostproto.CompleteImageBuildRequest) (*hostproto.CompleteImageBuildResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	var outcome images.BuildOutcome
	switch o := req.GetOutcome().(type) {
	case *hostproto.CompleteImageBuildRequest_Digest:
		outcome.Digest = o.Digest
	case *hostproto.CompleteImageBuildRequest_Failure:
		outcome.Failure = o.Failure
		if outcome.Failure == "" {
			outcome.Failure = "the build failed"
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "an outcome is required")
	}
	outcome.Transient = req.GetFailureTransient()
	for _, c := range req.GetConvertedLayers() {
		outcome.Converted = append(outcome.Converted, images.ConvertedLayer{Blob: c.GetBlobDigest(), DataBytes: c.GetDataBytes(), IndexBytes: c.GetIndexBytes()})
	}
	for _, u := range req.GetUploadedLayers() {
		outcome.Uploaded = append(outcome.Uploaded, images.UploadedLayer{Blob: u.GetBlobDigest(), ETags: u.GetPartEtags()})
	}
	uploads, err := s.images.CompleteBuild(ctx, hostFrom(ctx), container, outcome)
	var invalid *apitypes.Error
	if errors.As(err, &invalid) && invalid.Code == apitypes.InvalidRequest {
		return nil, status.Error(codes.InvalidArgument, invalid.Message)
	}
	if err != nil {
		return nil, s.grpcError(ctx, err)
	}
	resp := &hostproto.CompleteImageBuildResponse{}
	for _, u := range uploads {
		upload := &hostproto.LayerUpload{BlobDigest: u.Blob, DiffId: u.DiffID}
		if u.Index != "" {
			upload.IndexUrl, upload.DataPartUrls, upload.DataPartBytes = u.Index, u.DataParts, u.PartBytes
		}
		resp.LayerUploads = append(resp.LayerUploads, upload)
	}
	return resp, nil
}

// AppendImageBuildLogs stores a build container's output.
func (s *Server) AppendImageBuildLogs(ctx context.Context, req *hostproto.AppendImageBuildLogsRequest) (*hostproto.AppendImageBuildLogsResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	lines := make([]images.LogLine, len(req.GetLines()))
	for n, line := range req.GetLines() {
		data := line.GetData()
		if len(data) > maxBuildLogLine {
			data = data[:maxBuildLogLine]
		}
		at := time.Now()
		if line.GetTime() != nil {
			at = line.GetTime().AsTime()
		}
		lines[n] = images.LogLine{Data: strings.ReplaceAll(strings.ToValidUTF8(data, "�"), "\x00", ""), Time: at}
	}
	if err := s.images.AppendLogs(ctx, hostFrom(ctx), container, lines); err != nil {
		return nil, s.grpcError(ctx, err)
	}
	return &hostproto.AppendImageBuildLogsResponse{}, nil
}

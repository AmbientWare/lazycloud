package hostsession

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
)

type traceKey struct {
	workspace identity.WorkspaceID
	reference string
}

type startTrace struct {
	prefetch *hostproto.ImageTrace
	record   bool
}

func (s *Server) startTrace(ctx context.Context, cache *syncCache, workspace identity.WorkspaceID, reference string) startTrace {
	key := traceKey{workspace: workspace, reference: reference}
	if t, ok := cache.traces[key]; ok {
		return t
	}
	reads, record, err := s.images.StartupTrace(ctx, workspace, reference)
	if err != nil {
		s.logger.WarnContext(ctx, "reading the startup trace failed", "image", reference, "error", err)
		return startTrace{}
	}
	t := startTrace{record: record}
	if len(reads) > 0 {
		t.prefetch = &hostproto.ImageTrace{Reads: reads}
	}
	cache.traces[key] = t
	return t
}

func (sess *session) recordTrace(ctx context.Context, report *hostproto.StartupTrace) {
	id, err := uuid.Parse(report.GetContainerId())
	if err != nil || len(report.GetTrace().GetReads()) == 0 {
		return
	}
	workspace, reference, ok, err := sess.server.execution.ContainerImage(ctx, sess.host, execution.ContainerID(id))
	if err == nil && ok {
		err = sess.server.images.RecordTrace(ctx, workspace, reference, report.GetTrace().GetReads())
	}
	if err != nil && ctx.Err() == nil {
		msg := "storing a startup trace failed"
		if errors.Is(err, images.ErrInvalidTrace) {
			msg = "the host reported a startup trace that does not fit its image or the bound"
		}
		sess.server.logger.WarnContext(ctx, msg, "host", sess.host.String(), "container", id.String(), "error", err)
	}
}

func mountsPlatformVolume(mounts []*hostproto.VolumeMount) bool {
	return slices.ContainsFunc(mounts, func(m *hostproto.VolumeMount) bool { return m.GetVolume() != nil })
}

func (s *Server) volumeTrace(ctx context.Context, cache *syncCache, start execution.StartCommand, mounts []*hostproto.VolumeMount) *hostproto.VolumeTrace {
	if !mountsPlatformVolume(mounts) {
		return nil
	}
	if t, ok := cache.volumeTraces[start.Workload]; ok {
		return t
	}
	reads, record, err := s.storage.VolumeTrace(ctx, start.Workspace, start.Workload)
	if err != nil {
		s.logger.WarnContext(ctx, "reading the volume trace failed", "workload", start.Workload.String(), "error", err)
		return &hostproto.VolumeTrace{}
	}
	t := &hostproto.VolumeTrace{Reads: reads, Record: record}
	cache.volumeTraces[start.Workload] = t
	return t
}

func (sess *session) volumePeers(ctx context.Context, cache *syncCache, start execution.StartCommand, mounts []*hostproto.VolumeMount) []string {
	if !mountsPlatformVolume(mounts) {
		return nil
	}
	if peers, ok := cache.volumePeers[start.Workspace]; ok {
		return peers
	}
	peers, err := sess.server.execution.VolumePeers(ctx, sess.host, start.Workspace)
	if err != nil {
		sess.server.logger.WarnContext(ctx, "reading the volume peers failed", "host", sess.host.String(), "workspace", start.Workspace.String(), "error", err)
		return nil
	}
	cache.volumePeers[start.Workspace] = peers
	return peers
}

func (sess *session) recordVolumeTrace(ctx context.Context, report *hostproto.ContainerVolumeTrace) {
	id, err := uuid.Parse(report.GetContainerId())
	if err != nil || len(report.GetReads()) == 0 {
		return
	}
	workspace, workload, ok, err := sess.server.execution.ContainerWorkload(ctx, sess.host, execution.ContainerID(id))
	if err == nil && ok {
		err = sess.server.storage.RecordVolumeTrace(ctx, workspace, workload, id, report.GetReads())
	}
	if err != nil && ctx.Err() == nil {
		sess.server.logger.WarnContext(ctx, "storing a volume trace failed", "host", sess.host.String(), "container", id.String(), "error", err)
	}
}

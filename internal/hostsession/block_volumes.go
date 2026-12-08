package hostsession

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// ResizeAckWait is how long a host may take to grow a volume's filesystem
// before it is asked again. A host waits for the larger device and drops a
// resize that arrives while one runs.
const ResizeAckWait = time.Minute

func (s *Server) blockVolumeError(ctx context.Context, err error) error {
	var busy *storage.BlockVolumeBusyError
	switch {
	case errors.As(err, &busy):
		return status.Error(codes.Aborted, busy.Error())
	case errors.Is(err, storage.ErrHostBootUnknown):
		return status.Error(codes.Unavailable, storage.ErrHostBootUnknown.Error())
	case errors.Is(err, storage.ErrStaleBlockVolumeLease):
		return status.Error(codes.FailedPrecondition, storage.ErrStaleBlockVolumeLease.Error())
	case errors.Is(err, storage.ErrBlockVolumeLost):
		return status.Error(codes.FailedPrecondition, storage.ErrBlockVolumeLost.Error())
	case errors.Is(err, storage.ErrNoBlockVolume):
		return status.Error(codes.NotFound, storage.ErrNoBlockVolume.Error())
	case ctx.Err() != nil:
		return s.grpcError(ctx, err)
	}
	s.logger.ErrorContext(ctx, "block volume call failed", "host", hostFrom(ctx).String(), "error", err)
	return status.Error(codes.Unavailable, "the block volume call failed; try again")
}

// AcquireBlockVolume grants the block volume of a database's container to
// the calling host.
func (s *Server) AcquireBlockVolume(ctx context.Context, req *hostproto.AcquireBlockVolumeRequest) (*hostproto.AcquireBlockVolumeResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	host := hostFrom(ctx)
	changed, unsubscribe := s.listener.Subscribe(database.ChannelHost, host.String())
	defer unsubscribe()
	hold := time.NewTimer(hostproto.AcquireBlockVolumeHold)
	defer hold.Stop()
	for {
		grant, err := s.storage.AcquireBlockVolume(ctx, host, uuid.UUID(container))
		if err == nil {
			return &hostproto.AcquireBlockVolumeResponse{Ec2VolumeId: grant.EC2VolumeID, Epoch: grant.Epoch, FormatAllowed: grant.FormatAllowed}, nil
		}
		var busy *storage.BlockVolumeBusyError
		if !errors.As(err, &busy) || busy.Reason != storage.BlockVolumeMoving {
			return nil, s.blockVolumeError(ctx, err)
		}
		select {
		case <-changed:
		case <-hold.C:
			return nil, s.blockVolumeError(ctx, err)
		case <-s.lifetime.Done():
			return nil, status.Error(codes.Unavailable, "the server is shutting down")
		case <-ctx.Done():
			return nil, s.grpcError(ctx, ctx.Err())
		}
	}
}

// ReportBlockVolumeMounted records that the calling host mounted the volume
// it holds for the container.
func (s *Server) ReportBlockVolumeMounted(ctx context.Context, req *hostproto.ReportBlockVolumeMountedRequest) (*hostproto.ReportBlockVolumeMountedResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	if err := s.storage.ReportBlockVolumeMounted(ctx, hostFrom(ctx), uuid.UUID(container), req.GetEpoch()); err != nil {
		return nil, s.blockVolumeError(ctx, err)
	}
	return &hostproto.ReportBlockVolumeMountedResponse{}, nil
}

// ReleaseBlockVolume records that the calling host unmounted the volume it
// held for the container.
func (s *Server) ReleaseBlockVolume(ctx context.Context, req *hostproto.ReleaseBlockVolumeRequest) (*hostproto.ReleaseBlockVolumeResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	if err := s.storage.ReleaseBlockVolume(ctx, hostFrom(ctx), uuid.UUID(container), req.GetEpoch()); err != nil {
		return nil, s.blockVolumeError(ctx, err)
	}
	return &hostproto.ReleaseBlockVolumeResponse{}, nil
}

// RecordBlockVolumeGrowFailure records or clears why the calling host could
// not grow the filesystem of the volume it holds for the container.
func (s *Server) RecordBlockVolumeGrowFailure(ctx context.Context, req *hostproto.RecordBlockVolumeGrowFailureRequest) (*hostproto.RecordBlockVolumeGrowFailureResponse, error) {
	container, err := parseContainer(req.GetContainerId())
	if err != nil {
		return nil, err
	}
	var failure *string
	if f := req.GetFailure(); f != nil {
		failure = new(f.GetMessage())
	}
	if err := s.storage.RecordBlockVolumeGrowFailure(ctx, hostFrom(ctx), uuid.UUID(container), req.GetEpoch(), failure); err != nil {
		return nil, s.blockVolumeError(ctx, err)
	}
	return &hostproto.RecordBlockVolumeGrowFailureResponse{}, nil
}

type volumeResize struct {
	sentAt time.Time
	acked  bool
}

func (sess *session) syncBlockVolumes(ctx context.Context) error {
	if !sess.databaseHost {
		return nil
	}
	volumes, err := sess.server.storage.HostBlockVolumes(ctx, sess.host)
	if err != nil {
		return sess.server.grpcError(ctx, err)
	}
	held := make(map[string]*volumeResize, len(volumes))
	for _, v := range volumes {
		id := "resize:" + v.Volume.String() + ":" + strconv.FormatInt(v.Epoch, 10) + ":" + strconv.Itoa(int(v.SizeGiB))
		resize := sess.resizes[id]
		if resize == nil {
			resize = &volumeResize{}
		}
		held[id] = resize
		if resize.acked || time.Since(resize.sentAt) < sess.server.config.ResizeAckWait {
			continue
		}
		if err := sess.stream.Send(&hostproto.ServerMessage{CommandId: id, Body: &hostproto.ServerMessage_ResizeBlockVolume{ResizeBlockVolume: &hostproto.ResizeBlockVolume{
			ContainerId: v.Container.String(), Epoch: v.Epoch, SizeGib: v.SizeGiB,
		}}}); err != nil {
			return fmt.Errorf("send resize of block volume %s: %w", v.Volume, err)
		}
		resize.sentAt = time.Now()
	}
	sess.resizes = held
	return nil
}

func (sess *session) resizeAcked(command string) {
	if resize := sess.resizes[command]; resize != nil {
		resize.acked = true
	}
}

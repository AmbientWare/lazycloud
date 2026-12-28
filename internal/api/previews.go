package api

import (
	"context"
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

const renewEvery = 15 * time.Second

func (s *server) previewOut(ctx context.Context, p control.Preview) (apitypes.Preview, error) {
	out := apitypes.Preview{
		Id: p.Release, App: p.App, Name: p.Name, Kind: p.Kind, State: apitypes.PreviewStateStarting,
		Url: s.owners.Edge.PreviewURL(p.Release, p.Spec), CreatedAt: p.CreatedAt,
	}
	if p.Live {
		expires := p.LeaseExpiresAt
		if p.DeadlineAt != nil {
			expires = pick.Earlier(*p.DeadlineAt, expires)
		}
		out.ExpiresAt = &expires
	}
	c, found, err := s.owners.Execution.NewestContainer(ctx, p.Release)
	if err != nil {
		return apitypes.Preview{}, err
	}
	if found {
		id := uuid.UUID(c.ID)
		out.ContainerId = &id
		if c.State == execution.ContainerReady && !c.ChangesDue {
			out.State = apitypes.PreviewStateReady
		}
	}
	failure, err := s.owners.Execution.GaveUp(ctx, p.Release)
	if err != nil {
		return apitypes.Preview{}, err
	}
	if failure != nil {
		reason := apitypes.StopReason(failure.Kind)
		out.StopReason, out.Error = &reason, &failure.Message
	}
	if !p.Live || failure != nil {
		out.State = apitypes.PreviewStateStopped
	}
	return out, nil
}

func (s *server) CreatePreview(ctx context.Context, req CreatePreviewRequestObject) (CreatePreviewResponseObject, error) {
	ws := workspaceFrom(ctx)
	caller, err := s.principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.admitSpec(ctx, ws.ID, &req.Body.Spec); err != nil {
		return nil, err
	}
	p, err := s.owners.Control.CreatePreview(ctx, ws.ID, caller.User, req.App, req.Body.Spec, pick.Value(req.Body.TimeoutSeconds))
	if err != nil {
		return nil, err
	}
	out, err := s.previewOut(ctx, p)
	if err != nil {
		return nil, err
	}
	return CreatePreview201JSONResponse(out), nil
}

func (s *server) preview(ctx context.Context, id uuid.UUID) (identity.Workspace, control.Preview, error) {
	ws := workspaceFrom(ctx)
	p, err := s.owners.Control.GetPreview(ctx, ws.ID, id)
	return ws, p, err
}

func (s *server) GetPreview(ctx context.Context, req GetPreviewRequestObject) (GetPreviewResponseObject, error) {
	out, err := s.awaitPreview(ctx, workspaceFrom(ctx).ID, req.Preview, waitFor(ctx, req.Params.WaitSeconds))
	if err != nil {
		return nil, err
	}
	return GetPreview200JSONResponse(out), nil
}

func (s *server) awaitPreview(ctx context.Context, workspace identity.WorkspaceID, id uuid.UUID, wait time.Duration) (apitypes.Preview, error) {
	wake, cancel := s.owners.Listener.Subscribe(database.ChannelClaim, id.String())
	defer cancel()
	deadline := time.After(wait)
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	var renewed time.Time
	for {
		p, err := s.owners.Control.GetPreview(ctx, workspace, id)
		if err != nil {
			return apitypes.Preview{}, err
		}
		out, err := s.previewOut(ctx, p)
		if err != nil {
			return apitypes.Preview{}, err
		}
		if out.State != apitypes.PreviewStateStarting || wait == 0 {
			return out, nil
		}
		if time.Since(renewed) >= renewEvery {
			if _, err := s.owners.Control.RenewPreview(ctx, id); err != nil {
				return apitypes.Preview{}, err
			}
			renewed = time.Now()
		}
		select {
		case <-wake:
		case <-poll.C:
		case <-deadline:
			return out, nil
		case <-ctx.Done():
			return out, nil
		}
	}
}

func (s *server) StopPreview(ctx context.Context, req StopPreviewRequestObject) (StopPreviewResponseObject, error) {
	ws, _, err := s.preview(ctx, req.Preview)
	if err != nil {
		return nil, err
	}
	if err := s.owners.Control.StopPreview(ctx, ws.ID, req.Preview); err != nil {
		return nil, err
	}
	p, err := s.owners.Control.GetPreview(ctx, ws.ID, req.Preview)
	if err != nil {
		return nil, err
	}
	out, err := s.previewOut(ctx, p)
	if err != nil {
		return nil, err
	}
	return StopPreview200JSONResponse(out), nil
}

func (s *server) SyncPreviewFiles(ctx context.Context, req SyncPreviewFilesRequestObject) (SyncPreviewFilesResponseObject, error) {
	ws, p, err := s.preview(ctx, req.Preview)
	if err != nil {
		return nil, err
	}
	if err := s.grantSpec(ctx, ws.ID, p.Spec); err != nil {
		return nil, err
	}
	changes, err := storage.ParseDigest(req.Body.Source)
	if err != nil {
		return nil, apitypes.Invalid("source is not a lowercase hex digest")
	}
	if err := s.owners.Control.ChangePreview(ctx, ws.ID, p.Release, changes); err != nil {
		return nil, err
	}
	out, err := s.awaitPreview(ctx, ws.ID, p.Release, waitFor(ctx, req.Params.WaitSeconds))
	if err != nil {
		return nil, err
	}
	return SyncPreviewFiles200JSONResponse(out), nil
}

func (s *server) StreamPreviewOutput(ctx context.Context, req StreamPreviewOutputRequestObject) (StreamPreviewOutputResponseObject, error) {
	ws, p, err := s.preview(ctx, req.Preview)
	if err != nil {
		return nil, err
	}
	var renewed time.Time
	finished := func(ctx context.Context) (bool, error) {
		if time.Since(renewed) >= renewEvery {
			if _, err := s.owners.Control.RenewPreview(ctx, p.Release); err != nil {
				return false, err
			}
			renewed = time.Now()
		}
		now, err := s.owners.Control.GetPreview(ctx, ws.ID, p.Release)
		if err != nil || now.Live {
			return false, err
		}
		_, running, err := s.owners.Execution.NewestContainer(ctx, p.Release)
		return !running, err
	}
	query := execution.LogQuery{After: pick.Value(req.Params.After), Follow: pick.Value(req.Params.Follow), Heartbeat: logHeartbeat}
	return ndjson(s, ctx, containerLogOut, func(emit func([]execution.ContainerLogEntry) error) error {
		return s.owners.Execution.StreamPreviewOutput(ctx, s.owners.Listener, p.Workload, p.Release, query, finished, emit)
	}, "preview output stream", "preview", p.Release.String()), nil
}

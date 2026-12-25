package api

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

var errPreviewNotRunning error = &apitypes.Error{Code: apitypes.Conflict, Message: "the preview has no ready container"}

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
		if c.State == execution.ContainerReady {
			out.State = apitypes.PreviewStateReady
		}
	}
	if p.LoadError != nil {
		reason := apitypes.StopReasonLoadError
		out.StopReason, out.Error = &reason, p.LoadError
	}
	if !p.Live || p.LoadError != nil {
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
	ws, p, err := s.preview(ctx, req.Preview)
	if err != nil {
		return nil, err
	}
	wait := time.Duration(pick.Value(req.Params.WaitSeconds)) * time.Second
	wake, cancel := s.owners.Listener.Subscribe(database.ChannelClaim, p.Release.String())
	defer cancel()
	deadline := time.After(wait)
	poll := time.NewTicker(500 * time.Millisecond)
	defer poll.Stop()
	var renewed time.Time
	for {
		out, err := s.previewOut(ctx, p)
		if err != nil {
			return nil, err
		}
		if out.State != apitypes.PreviewStateStarting || wait == 0 {
			return GetPreview200JSONResponse(out), nil
		}
		if time.Since(renewed) >= renewEvery {
			if _, err := s.owners.Control.RenewPreview(ctx, p.Release); err != nil {
				return nil, err
			}
			renewed = time.Now()
		}
		select {
		case <-wake:
		case <-poll.C:
		case <-deadline:
			return GetPreview200JSONResponse(out), nil
		case <-ctx.Done():
			return GetPreview200JSONResponse(out), nil
		}
		if p, err = s.owners.Control.GetPreview(ctx, ws.ID, p.Release); err != nil {
			return nil, err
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
	c, found, err := s.owners.Execution.NewestContainer(ctx, p.Release)
	if err != nil {
		return nil, err
	}
	if !p.Live || !found || c.State != execution.ContainerReady || c.Host == nil {
		return nil, errPreviewNotRunning
	}
	var source *hostproto.Source
	if req.Params.Source != nil {
		digest, err := storage.ParseDigest(*req.Params.Source)
		if err != nil {
			return nil, apitypes.Invalid("source is not a lowercase hex digest")
		}
		url, err := s.owners.Storage.SourceURL(ctx, ws.ID, digest)
		if err != nil {
			return nil, err
		}
		source = &hostproto.Source{Sha256: digest.String(), Url: url}
	}
	written, removed, err := s.owners.Edge.Sync(ctx, *c.Host, uuid.UUID(c.ID), source, req.Body)
	if err != nil {
		return nil, err
	}
	return SyncPreviewFiles200JSONResponse{Written: written, Removed: removed}, nil
}

func (s *server) StreamPreviewOutput(ctx context.Context, req StreamPreviewOutputRequestObject) (StreamPreviewOutputResponseObject, error) {
	_, p, err := s.preview(ctx, req.Preview)
	if err != nil {
		return nil, err
	}
	var renewed time.Time
	done := func(ctx context.Context) (bool, error) {
		if time.Since(renewed) < renewEvery {
			return false, nil
		}
		live, err := s.owners.Control.RenewPreview(ctx, p.Release)
		renewed = time.Now()
		return !live, err
	}
	after, follow := pick.Value(req.Params.After), pick.Value(req.Params.Follow)
	return ndjson(s, ctx, containerLogOut, func(emit func([]execution.ContainerLogEntry) error) error {
		return s.owners.Execution.StreamReleaseLogs(ctx, s.owners.Listener, p.Release, after, follow, logHeartbeat, done, emit)
	}, "preview output stream", "preview", p.Release.String()), nil
}

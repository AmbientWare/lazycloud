package api

import (
	"context"
	"fmt"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

func (s *server) ResolveImage(ctx context.Context, req ResolveImageRequestObject) (ResolveImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := grantedFromHere(ctx, pick.Value(req.Body.Secrets)); err != nil {
		return nil, err
	}
	resolution, err := s.owners.Images.Resolve(ctx, ws.ID, *req.Body)
	if err != nil {
		return nil, err
	}
	return ResolveImage200JSONResponse(resolutionOut(resolution)), nil
}

func (s *server) BuildImage(ctx context.Context, req BuildImageRequestObject) (BuildImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := grantedFromHere(ctx, pick.Value(req.Body.Secrets)); err != nil {
		return nil, err
	}
	force := pick.Value(req.Params.Force)
	resolution, err := s.owners.Images.Build(ctx, ws.ID, *req.Body, force)
	if err != nil {
		return nil, err
	}
	return BuildImage200JSONResponse(resolutionOut(resolution)), nil
}

func (s *server) PrepareImage(ctx context.Context, req PrepareImageRequestObject) (PrepareImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	resolution, err := s.owners.Images.Prepare(ctx, ws.ID, req.Image)
	if err != nil {
		return nil, err
	}
	return PrepareImage200JSONResponse(resolutionOut(resolution)), nil
}

func (s *server) GetImage(ctx context.Context, req GetImageRequestObject) (GetImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	image, err := s.owners.Images.Get(ctx, ws.ID, req.Image)
	if err != nil {
		return nil, err
	}
	return GetImage200JSONResponse(imageOut(image)), nil
}

func (s *server) ListImages(ctx context.Context, req ListImagesRequestObject) (ListImagesResponseObject, error) {
	ws := workspaceFrom(ctx)
	listed, next, err := s.owners.Images.List(ctx, ws.ID, pick.Value(req.Params.Cursor), pick.Or(req.Params.Limit, defaultLimit))
	if err != nil {
		return nil, err
	}
	page := apitypes.ImagePage{Images: make([]apitypes.Image, len(listed))}
	for n, image := range listed {
		page.Images[n] = imageOut(image)
	}
	if next != "" {
		page.NextCursor = &next
	}
	return ListImages200JSONResponse(page), nil
}

func (s *server) DeleteImage(ctx context.Context, req DeleteImageRequestObject) (DeleteImageResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.owners.Images.Delete(ctx, ws.ID, req.Image); err != nil {
		return nil, err
	}
	return DeleteImage204Response{}, nil
}

func (s *server) GetImageBuild(ctx context.Context, req GetImageBuildRequestObject) (GetImageBuildResponseObject, error) {
	ws := workspaceFrom(ctx)
	wait := time.Duration(pick.Value(req.Params.WaitSeconds)) * time.Second
	build, err := s.owners.Images.GetBuild(ctx, s.owners.Listener, ws.ID, req.Build, wait)
	if err != nil {
		return nil, err
	}
	return GetImageBuild200JSONResponse(buildOut(build)), nil
}

func (s *server) StreamImageBuildLogs(ctx context.Context, req StreamImageBuildLogsRequestObject) (StreamImageBuildLogsResponseObject, error) {
	ws := workspaceFrom(ctx)
	if _, err := s.owners.Images.GetBuild(ctx, s.owners.Listener, ws.ID, req.Build, 0); err != nil {
		return nil, err
	}
	after, follow := pick.Value(req.Params.After), pick.Value(req.Params.Follow)
	line := func(e images.LogEntry) apitypes.ImageBuildLogEntry {
		return apitypes.ImageBuildLogEntry{Id: e.ID, Attempt: e.Attempt, Data: e.Data, Time: e.Time}
	}
	return ndjson(s, ctx, line, func(emit func([]images.LogEntry) error) error {
		return s.owners.Images.StreamLogs(ctx, s.owners.Listener, ws.ID, req.Build, after, follow, logHeartbeat, emit)
	}, "build log stream", "build", req.Build.String()), nil
}

func (s *server) admitSpecs(ctx context.Context, workspace identity.WorkspaceID, req *apitypes.DeploymentRequest) error {
	for n := range req.Workloads {
		if err := s.admitSpec(ctx, workspace, &req.Workloads[n]); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) admitSpec(ctx context.Context, workspace identity.WorkspaceID, spec *apitypes.WorkloadSpec) error {
	if err := s.owners.Compute.CheckPlacement(ctx, workspace, *spec); err != nil {
		return err
	}
	if err := s.grantSpec(ctx, workspace, *spec); err != nil {
		return err
	}
	image := &spec.Image
	image.Reference = nil
	if image.ImageId == nil {
		return nil
	}
	reference, err := s.owners.Images.Deployable(ctx, workspace, *image.ImageId, string(image.PythonVersion))
	if err != nil {
		return fmt.Errorf("function %s: %w", spec.Name, err)
	}
	image.Reference = &reference
	return nil
}

func (s *server) grantSpec(ctx context.Context, workspace identity.WorkspaceID, spec apitypes.WorkloadSpec) error {
	used := secrets.Used(spec)
	if id := spec.Image.ImageId; id != nil {
		built, err := s.owners.Images.BuildSecrets(ctx, workspace, *id)
		if err != nil {
			return fmt.Errorf("function %s: %w", spec.Name, err)
		}
		used = append(used, built...)
	}
	return grantedFromHere(ctx, used)
}

func imageOut(i images.Image) apitypes.Image {
	return apitypes.Image{
		Id: i.ID, Kind: i.Kind, PythonVersion: i.PythonVersion, Architecture: apitypes.ImageArchitecture(i.Architecture),
		Ready: i.Reference != nil, CreatedAt: i.CreatedAt, ReadyAt: i.ReadyAt,
	}
}

func buildOut(b images.Build) apitypes.ImageBuild {
	out := apitypes.ImageBuild{
		Id: b.ID, ImageId: b.ImageID, Status: apitypes.ImageBuildStatus(b.Status), Phase: apitypes.ImageBuildPhase(b.Phase),
		Attempt: b.Attempt, CreatedAt: b.CreatedAt, FinishedAt: b.FinishedAt,
	}
	if b.Failure != "" {
		out.Failure = &b.Failure
	}
	return out
}

func resolutionOut(r images.Resolution) apitypes.ImageResolution {
	out := apitypes.ImageResolution{Image: imageOut(r.Image)}
	if r.Build != nil {
		b := buildOut(*r.Build)
		out.Build = &b
	}
	return out
}

package api

import (
	"context"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func (s *server) ListApps(ctx context.Context, req ListAppsRequestObject) (ListAppsResponseObject, error) {
	ws := workspaceFrom(ctx)
	var state *control.AppState
	if req.Params.State != nil {
		st := control.AppState(*req.Params.State)
		state = &st
	}
	page, err := s.owners.Control.ListApps(ctx, ws.ID, control.AppFilter{State: state, Search: req.Params.Search, Scope: ws.Apps},
		pick.Or(req.Params.Limit, defaultPageLimit), pick.Value(req.Params.Cursor))
	if err != nil {
		return nil, err
	}
	return ListApps200JSONResponse{Apps: page.Apps, NextCursor: pick.NilIfZero(page.Next)}, nil
}

func (s *server) GetApp(ctx context.Context, req GetAppRequestObject) (GetAppResponseObject, error) {
	ws := workspaceFrom(ctx)
	app, err := s.owners.Control.GetApp(ctx, ws.ID, req.App)
	if err != nil {
		return nil, err
	}
	return GetApp200JSONResponse(app), nil
}

func (s *server) UpdateApp(ctx context.Context, req UpdateAppRequestObject) (UpdateAppResponseObject, error) {
	ws := workspaceFrom(ctx)
	update := s.owners.Control.ResumeApp
	if req.Body.Paused {
		update = s.owners.Control.PauseApp
	}
	app, err := update(ctx, ws.ID, req.App)
	if err != nil {
		return nil, err
	}
	return UpdateApp200JSONResponse(app), nil
}

func (s *server) DeleteApp(ctx context.Context, req DeleteAppRequestObject) (DeleteAppResponseObject, error) {
	ws := workspaceFrom(ctx)
	app, err := s.owners.Control.DeleteApp(ctx, ws.ID, req.App)
	if err != nil {
		return nil, err
	}
	return DeleteApp200JSONResponse(app), nil
}

func (s *server) PlanDeployment(ctx context.Context, req PlanDeploymentRequestObject) (PlanDeploymentResponseObject, error) {
	ws := workspaceFrom(ctx)
	for _, spec := range req.Body.Workloads {
		if err := s.owners.Compute.CheckPlacement(ctx, ws.ID, spec); err != nil {
			return nil, err
		}
	}
	plan, err := s.owners.Control.PlanDeployment(ctx, ws.ID, req.App, *req.Body)
	if err != nil {
		return nil, err
	}
	return PlanDeployment200JSONResponse(plan), nil
}

func (s *server) PrepareRelease(ctx context.Context, req PrepareReleaseRequestObject) (PrepareReleaseResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.admitSpec(ctx, ws.ID, req.Body); err != nil {
		return nil, err
	}
	release, err := s.owners.Control.PrepareRelease(ctx, ws.ID, req.App, *req.Body)
	if err != nil {
		return nil, err
	}
	return PrepareRelease200JSONResponse(release), nil
}

func (s *server) ListWorkloads(ctx context.Context, req ListWorkloadsRequestObject) (ListWorkloadsResponseObject, error) {
	ws := workspaceFrom(ctx)
	p := req.Params
	page, err := s.owners.Control.ListWorkloads(ctx, ws.ID, control.WorkloadFilter{App: p.App, Kind: p.Kind, Name: p.Name, ID: p.Id, Search: p.Search, Scope: ws.Apps},
		pick.Or(p.Limit, defaultPageLimit), pick.Value(p.Cursor))
	if err != nil {
		return nil, err
	}
	out := make([]apitypes.Workload, len(page.Workloads))
	for n, w := range page.Workloads {
		if out[n], err = s.workloadOut(ctx, ws, w); err != nil {
			return nil, err
		}
	}
	return ListWorkloads200JSONResponse{Workloads: out, NextCursor: pick.NilIfZero(page.Next)}, nil
}

func (s *server) findWorkload(ctx context.Context, app string, kind apitypes.WorkloadKind, name string) (identity.Workspace, control.WorkloadID, error) {
	ws := workspaceFrom(ctx)
	id, err := s.owners.Control.FindWorkload(ctx, ws.ID, control.WorkloadRef{App: app, Kind: kind, Name: name})
	return ws, id, err
}

func (s *server) invokeURLs(ws identity.Workspace, app string, spec apitypes.WorkloadSpec) (*string, *string) {
	url := s.owners.Edge.DeployedURL(ws.ID, app, spec)
	path := edge.InvokePath(ws.Name, app, spec.Kind, spec.Name)
	return &url, &path
}

func (s *server) readWorkload(ctx context.Context, ws identity.Workspace, id control.WorkloadID) (apitypes.Workload, error) {
	w, err := s.owners.Control.GetWorkload(ctx, ws.ID, id)
	if err != nil {
		return apitypes.Workload{}, err
	}
	return s.workloadOut(ctx, ws, w)
}

func (s *server) GetWorkload(ctx context.Context, req GetWorkloadRequestObject) (GetWorkloadResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	w, err := s.readWorkload(ctx, ws, id)
	if err != nil {
		return nil, err
	}
	release, err := s.owners.Control.Release(ctx, ws.ID, id, req.Params.Version)
	if err != nil {
		return nil, err
	}
	out := apitypes.WorkloadDetail{Workload: w, Release: release}
	switch req.Kind {
	case apitypes.WorkloadKindEndpoint, apitypes.WorkloadKindWeb:
		urls, err := s.owners.Edge.HTTPUrls(ctx, ws.Name, req.App, uuid.UUID(id), release)
		if err != nil {
			return nil, err
		}
		out.Http = &urls
		out.Release.Url, out.Release.InvokePath = &urls.Url, &urls.InvokePath
	case apitypes.WorkloadKindFunction:
		out.Release.Url, out.Release.InvokePath = s.invokeURLs(ws, req.App, release.Spec)
		schedule, err := s.owners.Schedules.ForFunction(ctx, ws.ID, req.App, req.Name)
		if err != nil {
			return nil, err
		}
		if schedule != nil {
			sched := scheduleOut(*schedule)
			out.Schedule = &sched
		}
	case apitypes.WorkloadKindPod, apitypes.WorkloadKindSandbox:
		out.Release.Url = w.Url
	}
	if ws.Apps.Limited {
		out.Release.Spec = control.CallSpec(out.Release.Spec)
	}
	return GetWorkload200JSONResponse(out), nil
}

func (s *server) StopWorkload(ctx context.Context, req StopWorkloadRequestObject) (StopWorkloadResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	w, err := s.owners.Control.StopWorkload(ctx, execution.CallerUser, ws.ID, id)
	if err != nil {
		return nil, err
	}
	out, err := s.workloadOut(ctx, ws, w)
	if err != nil {
		return nil, err
	}
	return StopWorkload200JSONResponse(out), nil
}

func (s *server) StartWorkload(ctx context.Context, req StartWorkloadRequestObject) (StartWorkloadResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	var version *int
	if req.Body != nil {
		version = req.Body.Version
	}
	w, err := s.owners.Control.StartWorkload(ctx, execution.CallerUser, ws.ID, id, version)
	if err != nil {
		return nil, err
	}
	out, err := s.workloadOut(ctx, ws, w)
	if err != nil {
		return nil, err
	}
	return StartWorkload200JSONResponse(out), nil
}

func (s *server) DeleteWorkload(ctx context.Context, req DeleteWorkloadRequestObject) (DeleteWorkloadResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	w, err := s.owners.Control.DeleteWorkload(ctx, execution.CallerUser, ws.ID, id)
	if err != nil {
		return nil, err
	}
	out, err := s.workloadOut(ctx, ws, w)
	if err != nil {
		return nil, err
	}
	return DeleteWorkload200JSONResponse(out), nil
}

func (s *server) ListWorkloadVersions(ctx context.Context, req ListWorkloadVersionsRequestObject) (ListWorkloadVersionsResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	page, err := s.owners.Control.ListVersions(ctx, ws.ID, id, pick.Or(req.Params.Limit, defaultPageLimit), pick.Value(req.Params.Cursor))
	if err != nil {
		return nil, err
	}
	return ListWorkloadVersions200JSONResponse{Versions: page.Versions, NextCursor: pick.NilIfZero(page.Next)}, nil
}

func (s *server) StreamWorkloadLogs(ctx context.Context, req StreamWorkloadLogsRequestObject) (StreamWorkloadLogsResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	return s.logStream(ctx, ws, execution.LogSource{Kind: execution.LogsOfWorkload, ID: uuid.UUID(id)},
		req.Params.After, req.Params.Tail, req.Params.Follow)
}

func (s *server) StreamWorkloadOutput(ctx context.Context, req StreamWorkloadOutputRequestObject) (StreamWorkloadOutputResponseObject, error) {
	ws, id, err := s.findWorkload(ctx, req.App, req.Kind, req.Name)
	if err != nil {
		return nil, err
	}
	query := execution.LogQuery{
		After: pick.Value(req.Params.After), Tail: pick.Value(req.Params.Tail), Follow: pick.Value(req.Params.Follow), Heartbeat: logHeartbeat,
	}
	return ndjson(s, ctx, containerLogOut, func(emit func([]execution.ContainerLogEntry) error) error {
		return s.owners.Execution.StreamWorkloadOutput(ctx, s.owners.Listener, ws.ID, uuid.UUID(id), query, emit)
	}, "workload output stream", "workload", id), nil
}

func (s *server) ListTasks(ctx context.Context, req ListTasksRequestObject) (ListTasksResponseObject, error) {
	ws := workspaceFrom(ctx)
	filter := execution.TaskFilter{
		App: req.Params.App, Function: req.Params.Function, Search: req.Params.Search, Version: req.Params.Version,
		RootOnly: pick.Value(req.Params.RootOnly),
	}
	if req.Params.Status != nil {
		st := execution.TaskStatus(*req.Params.Status)
		filter.Status = &st
	}
	page, err := s.owners.Execution.ListTasks(ctx, ws.ID, filter, pick.Or(req.Params.Limit, defaultPageLimit), pick.Value(req.Params.Cursor))
	if err != nil {
		return nil, err
	}
	out := ListTasks200JSONResponse{Tasks: make([]apitypes.Task, len(page.Tasks)), NextCursor: pick.NilIfZero(page.Next)}
	for n, task := range page.Tasks {
		out.Tasks[n] = execution.APITask(task)
	}
	return out, nil
}

func (s *server) CancelTasks(ctx context.Context, req CancelTasksRequestObject) (CancelTasksResponseObject, error) {
	ws := workspaceFrom(ctx)
	result, err := s.owners.Execution.CancelTasks(ctx, ws.ID, database.IDs[execution.TaskID](req.Body.TaskIds))
	if err != nil {
		return nil, err
	}
	return CancelTasks200JSONResponse{Cancelled: database.IDs[uuid.UUID](result.Cancelled), Skipped: database.IDs[uuid.UUID](result.Skipped)}, nil
}

func (s *server) RerunTask(ctx context.Context, req RerunTaskRequestObject) (RerunTaskResponseObject, error) {
	ws := workspaceFrom(ctx)
	task, err := s.owners.Execution.RerunTask(ctx, ws.ID, execution.TaskID(req.Task), submitterFrom(ctx))
	if err != nil {
		return nil, err
	}
	return RerunTask201JSONResponse(execution.APITask(task)), nil
}

func (s *server) ListContainers(ctx context.Context, req ListContainersRequestObject) (ListContainersResponseObject, error) {
	ws := workspaceFrom(ctx)
	p := req.Params
	filter := execution.ContainerFilter{Live: pick.Value(p.Live), App: p.App, Workload: p.WorkloadId}
	page, err := s.owners.Execution.ListContainers(ctx, ws.ID, filter, pick.Or(p.Limit, defaultPageLimit), pick.Value(p.Cursor))
	if err != nil {
		return nil, err
	}
	out := ListContainers200JSONResponse{Containers: make([]apitypes.Container, len(page.Containers)), NextCursor: pick.NilIfZero(page.Next)}
	for n, c := range page.Containers {
		out.Containers[n] = containerOut(c)
	}
	return out, nil
}

func (s *server) GetContainer(ctx context.Context, req GetContainerRequestObject) (GetContainerResponseObject, error) {
	ws := workspaceFrom(ctx)
	c, err := s.owners.Execution.GetContainer(ctx, ws.ID, execution.ContainerID(req.Container))
	if err != nil {
		return nil, err
	}
	return GetContainer200JSONResponse(containerOut(c)), nil
}

func (s *server) StopContainer(ctx context.Context, req StopContainerRequestObject) (StopContainerResponseObject, error) {
	ws := workspaceFrom(ctx)
	if _, err := s.userContainer(ctx, execution.ContainerID(req.Container)); err != nil {
		return nil, err
	}
	c, err := s.owners.Execution.StopContainer(ctx, execution.CallerUser, ws.ID, execution.ContainerID(req.Container))
	if err != nil {
		return nil, err
	}
	return StopContainer200JSONResponse(containerOut(c)), nil
}

func (s *server) StreamContainerLogs(ctx context.Context, req StreamContainerLogsRequestObject) (StreamContainerLogsResponseObject, error) {
	ws := workspaceFrom(ctx)
	return s.logStream(ctx, ws, execution.LogSource{Kind: execution.LogsOfContainer, ID: req.Container},
		req.Params.After, req.Params.Tail, req.Params.Follow)
}

func containerOut(c execution.Container) apitypes.Container {
	out := apitypes.Container{
		Id: uuid.UUID(c.ID), App: c.App, Name: c.Function, ReleaseId: c.Release, Version: c.Version,
		State: apitypes.ContainerState(c.State), ExitMessage: c.ExitMessage, Slots: c.Slots, RunningTasks: c.RunningTasks,
		CpuMillis: int64(c.CPUMillis), MemoryMib: c.MemoryBytes >> 20,
		CreatedAt: c.CreatedAt, ReadyAt: c.ReadyAt, StoppedAt: c.StoppedAt,
		Kind: &c.Kind, ExitCode: c.ExitCode, Machine: c.Host, GpuCount: &c.GPUCount, ExpiresAt: c.ExpiresAt,
	}
	purpose := apitypes.ContainerPurpose(c.Purpose)
	out.Purpose = &purpose
	if c.StopReason != nil {
		r := apitypes.StopReason(*c.StopReason)
		out.StopReason = &r
	}
	if c.Image != "" {
		out.Image = &c.Image
	}
	return out
}

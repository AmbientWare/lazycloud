package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

type server struct {
	owners Owners
	cfg    Config
	logger *slog.Logger
}

var _ StrictServerInterface = (*server)(nil)

func refusedToContainers(operationID string) bool {
	switch operationID {
	case "ScaleWorkload", "GetDevbox", "StartDevbox", "StopDevbox", "ListSandboxes", "GetSandboxStats",
		"CreateSshCertificate", "ListSshHosts", "SetContainerTtl", "GetContainerNetwork", "SetContainerNetwork",
		"SnapshotContainer", "DeleteMemorySnapshot", "CreateFilesystemImage", "OpenContainerShell", "OpenSshTunnel",
		"GetDatabaseOptions", "ListDatabases", "CreateDatabase", "GetDatabase", "UpdateDatabase", "DeleteDatabase", "StartDatabase", "StopDatabase",
		"StreamDatabaseLogs", "CreateDatabaseBackup", "ListDatabaseBackups", "GetDatabaseBackup", "DeleteDatabaseBackup",
		"ListDatabaseCredentials", "CreateDatabaseCredential", "GetDatabaseCredential", "RotateDatabaseCredential", "DeleteDatabaseCredential",
		"SetSecret", "DeleteSecret":
		return true
	}
	return false
}

func identityScoped(operationID string) bool {
	switch operationID {
	case "GetWorkspace", "RenameWorkspace", "DeleteWorkspace", "ListMembers", "SetMemberRole", "SetViewerApps", "RemoveMember",
		"ListInvitations", "CreateInvitation", "RevokeInvitation", "ResendInvitation":
		return true
	}
	return false
}

type viewerAccess int

const (
	viewerRefused viewerAccess = iota
	viewerAppInPath
	viewerScopedByHandler
)

func viewerAccessTo(operationID string) viewerAccess {
	switch operationID {
	case "GetApp", "GetWorkload", "SubmitTasks", "RunTask", "InvokeFunction":
		return viewerAppInPath
	case "ListApps", "ListWorkloads", "GetTask", "GetTaskResult", "WaitTasks", "CancelTask":
		return viewerScopedByHandler
	}
	return viewerRefused
}

type workspaceKey struct{}

const scopeExtension = "x-lazycloud-scope"

func (s *server) authorize(ctx context.Context, operation *openapi3.Operation, params map[string]string) (context.Context, error) {
	operationID := operation.OperationID
	if _, ok := containerFrom(ctx); ok && refusedToContainers(operationID) {
		return nil, errFromContainer
	}
	if operation.Extensions[scopeExtension] == "account" {
		p, err := s.principal(ctx)
		if err == nil {
			err = p.RequireAccount()
		}
		if err != nil {
			return nil, err
		}
	}
	name := params["workspace"]
	if name == "" || identityScoped(operationID) {
		return ctx, nil
	}
	access := viewerAccessTo(operationID)
	required := identity.RoleMember
	if access != viewerRefused {
		required = identity.RoleViewer
	}
	var apps []string
	if access == viewerAppInPath {
		apps = []string{params["app"]}
	}
	ws, err := s.authorizeWhileAccessLasts(ctx, name, required, apps...)
	if err != nil {
		return nil, err
	}
	return context.WithValue(ctx, workspaceKey{}, ws), nil
}

func workspaceFrom(ctx context.Context) identity.Workspace {
	ws, _ := ctx.Value(workspaceKey{}).(identity.Workspace)
	return ws
}

func (s *server) workspace(ctx context.Context, name string, required identity.Role) (identity.Workspace, error) {
	if c, ok := containerFrom(ctx); ok {
		return c.AuthorizeWorkspace(name)
	}
	p, ok := principalFrom(ctx)
	if !ok {
		return identity.Workspace{}, identity.ErrUnauthenticated
	}
	return s.owners.Identity.AuthorizeWorkspaceRole(ctx, p, name, required)
}

func (s *server) taskInReach(ctx context.Context, ws identity.Workspace, id execution.TaskID) error {
	if !ws.Apps.Limited {
		return nil
	}
	task, err := s.owners.Execution.GetTask(ctx, s.owners.Listener, ws.ID, id, 0)
	if err != nil {
		return err
	}
	if p, _ := principalFrom(ctx); task.SubmittedBy == nil || *task.SubmittedBy != p.User {
		return identity.ErrNotFound
	}
	return ws.Apps.Require(task.App)
}

func submitterFrom(ctx context.Context) *identity.UserID {
	if p, ok := principalFrom(ctx); ok {
		return &p.User
	}
	return nil
}

func (s *server) CreateSourceUpload(ctx context.Context, req CreateSourceUploadRequestObject) (CreateSourceUploadResponseObject, error) {
	ws := workspaceFrom(ctx)
	digest, err := storage.ParseDigest(req.Body.Sha256)
	if err != nil {
		return nil, err
	}
	upload, err := s.owners.Storage.RegisterSource(ctx, ws.ID, digest, req.Body.SizeBytes)
	if err != nil {
		return nil, err
	}
	out := CreateSourceUpload200JSONResponse{Sha256: digest.String(), Present: upload.Present}
	if upload.Upload != nil {
		out.Upload = &apitypes.UploadTarget{
			Url: upload.Upload.URL, Method: apitypes.UploadTargetMethod(upload.Upload.Method),
			Headers: upload.Upload.Headers, ExpiresAt: upload.Upload.ExpiresAt,
		}
	}
	return out, nil
}

func (s *server) DeployApp(ctx context.Context, req DeployAppRequestObject) (DeployAppResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.admitSpecs(ctx, ws.ID, req.Body); err != nil {
		return nil, err
	}
	deployment, err := s.owners.Control.Deploy(ctx, ws.ID, req.App, *req.Body)
	if err != nil {
		return nil, err
	}
	for n, release := range deployment.Releases {
		if release.Spec.Http != nil || release.Spec.Kind == apitypes.WorkloadKindFunction {
			deployment.Releases[n].Url, deployment.Releases[n].InvokePath = s.invokeURLs(ws, req.App, release.Spec)
		}
		if url := s.owners.Edge.PodURL(release.Id, release.Spec); release.Spec.Pod != nil && url != "" {
			deployment.Releases[n].Url = &url
		}
	}
	return DeployApp200JSONResponse(deployment), nil
}

func (s *server) SubmitTasks(ctx context.Context, req SubmitTasksRequestObject) (SubmitTasksResponseObject, error) {
	ws := workspaceFrom(ctx)
	submit, err := s.submitRequest(ctx, ws, req.App, req.Name, req.Body.Inputs, req.Body.ReleaseId, req.Body.ParentTaskId)
	if err != nil {
		return nil, err
	}
	tasks, err := s.owners.Execution.Submit(ctx, submit)
	if err != nil {
		return nil, err
	}
	out := SubmitTasks201JSONResponse{Tasks: make([]apitypes.Task, len(tasks))}
	for n, task := range tasks {
		out.Tasks[n] = execution.APITask(task)
	}
	return out, nil
}

func (s *server) submitRequest(ctx context.Context, ws identity.Workspace, app, function string, in []apitypes.TaskInput, release, parent *uuid.UUID) (execution.SubmitRequest, error) {
	inputs := make([]execution.TaskInput, len(in))
	for n, input := range in {
		payload, err := payloadFrom(apitypes.Payload{
			Encoding: apitypes.PayloadEncoding(input.Encoding), Value: input.Value, Data: input.Data,
		})
		if err != nil {
			return execution.SubmitRequest{}, fmt.Errorf("input %d: %w", n, err)
		}
		inputs[n] = execution.TaskInput{Payload: payload}
		if input.DependsOn != nil {
			for _, dep := range *input.DependsOn {
				if err := s.taskInReach(ctx, ws, execution.TaskID(dep)); err != nil {
					return execution.SubmitRequest{}, fmt.Errorf("input %d depends on task %s: %w", n, dep, err)
				}
				inputs[n].DependsOn = append(inputs[n].DependsOn, execution.TaskID(dep))
			}
		}
	}
	submit := execution.SubmitRequest{
		Workspace: ws.ID, App: app, Function: function, Inputs: inputs, Release: release, SubmittedBy: submitterFrom(ctx),
	}
	submit.GrantPickled = grantPickled(ctx)
	switch c, ok := containerFrom(ctx); {
	case ok && c.Task != nil:
		submit.Parent = (*execution.TaskID)(c.Task)
	case parent != nil:
		if err := s.taskInReach(ctx, ws, execution.TaskID(*parent)); err != nil {
			return execution.SubmitRequest{}, fmt.Errorf("parent task %s: %w", *parent, err)
		}
		submit.Parent = (*execution.TaskID)(parent)
	}
	return submit, nil
}

func grantPickled(ctx context.Context) execution.Grant {
	c, inside := containerFrom(ctx)
	if !inside {
		return nil
	}
	return func(spec apitypes.WorkloadSpec, buildSecrets []string) error {
		return pickledInputRefusal(specGranted(c, spec, buildSecrets))
	}
}

func pickledInputRefusal(err error) error {
	var refused *apitypes.Error
	if !errors.As(err, &refused) || refused.Code != apitypes.Forbidden {
		return err
	}
	return &apitypes.Error{Code: apitypes.Forbidden, Message: "cloudpickle input runs as code in the called function, so the calling container must list every secret that function uses, or send JSON input: " + refused.Message}
}

func (s *server) GetTask(ctx context.Context, req GetTaskRequestObject) (GetTaskResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.taskInReach(ctx, ws, execution.TaskID(req.Task)); err != nil {
		return nil, err
	}
	wait := time.Duration(pick.Value(req.Params.WaitSeconds)) * time.Second
	task, err := s.owners.Execution.GetTask(ctx, s.owners.Listener, ws.ID, execution.TaskID(req.Task), wait)
	if err != nil {
		return nil, err
	}
	return GetTask200JSONResponse(execution.APITask(task)), nil
}

func (s *server) GetTaskResult(ctx context.Context, req GetTaskResultRequestObject) (GetTaskResultResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.taskInReach(ctx, ws, execution.TaskID(req.Task)); err != nil {
		return nil, err
	}
	result, err := s.owners.Execution.TaskResult(ctx, ws.ID, execution.TaskID(req.Task))
	if err != nil {
		return nil, err
	}
	payload := GetTaskResult200JSONResponse(s.payloadOut(ctx, execution.TaskID(req.Task), result.Payload))
	return s.resultSent(ctx, ws.ID, result, payload.VisitGetTaskResultResponse), nil
}

func (s *server) resultSent(ctx context.Context, workspace identity.WorkspaceID, result execution.Result, send written) written {
	return func(w http.ResponseWriter) error {
		w, done := s.egressOf(ctx, w, workspace, result.App, result.Workload)
		defer done()
		return send(w)
	}
}

func (s *server) egressOf(ctx context.Context, w http.ResponseWriter, workspace identity.WorkspaceID, app, workload uuid.UUID) (http.ResponseWriter, func()) {
	if _, inside := containerFrom(ctx); inside {
		return w, func() {}
	}
	flow := s.owners.Edge.OpenFlow(workspace, app, workload)
	return flow.Writer(w), flow.Close
}

func (s *server) WaitTasks(ctx context.Context, req WaitTasksRequestObject) (WaitTasksResponseObject, error) {
	telemetry.SetWaits(ctx)
	ws := workspaceFrom(ctx)
	ids := make([]execution.TaskID, 0, len(req.Body.TaskIds))
	outOfReach := []uuid.UUID{}
	for _, id := range req.Body.TaskIds {
		err := s.taskInReach(ctx, ws, execution.TaskID(id))
		switch {
		case err == nil:
			ids = append(ids, execution.TaskID(id))
		case apitypes.CodeOf(err) == apitypes.NotFound:
			outOfReach = append(outOfReach, id)
		default:
			return nil, err
		}
	}
	wait := time.Duration(pick.Value(req.Body.WaitSeconds)) * time.Second
	if len(outOfReach) > 0 {
		wait = 0
	}
	found, err := s.owners.Execution.WaitTasks(ctx, s.owners.Listener, ws.ID, ids, wait)
	if err != nil {
		return nil, err
	}
	missing := append(outOfReach, database.IDs[uuid.UUID](found.Missing)...)
	return s.finishedSent(ctx, ws.ID, found.Finished, missing), nil
}

func (s *server) finishedSent(ctx context.Context, workspace identity.WorkspaceID, finished []execution.FinishedTask, missing []uuid.UUID) written {
	return func(w http.ResponseWriter) error {
		var body bytes.Buffer
		encoder := json.NewEncoder(&body)
		// encoding/json escapes each <, > and & to six bytes by default, and
		// execution's inline result budget counts raw bytes.
		encoder.SetEscapeHTML(false)
		encode := func(v any) error {
			if err := encoder.Encode(v); err != nil {
				return fmt.Errorf("encode finished tasks: %w", err)
			}
			body.Truncate(body.Len() - len("\n"))
			return nil
		}
		type carried struct {
			result     *execution.Result
			start, end int
		}
		var results []carried
		body.WriteString(`{"tasks":[`)
		for n, f := range finished {
			task := apitypes.FinishedTask{Task: execution.APITask(f.Task), ResultOmitted: f.ResultOmitted}
			if f.Result != nil {
				task.Result = new(s.payloadOut(ctx, f.Task.ID, f.Result.Payload))
			}
			if n > 0 {
				body.WriteByte(',')
			}
			start := body.Len()
			if err := encode(task); err != nil {
				return err
			}
			if f.Result != nil {
				results = append(results, carried{result: f.Result, start: start, end: body.Len()})
			}
		}
		body.WriteString(`],"missing_task_ids":`)
		if err := encode(missing); err != nil {
			return err
		}
		body.WriteByte('}')
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		payload, at := body.Bytes(), 0
		for _, r := range results {
			if _, err := w.Write(payload[at:r.start]); err != nil {
				return err
			}
			counted, done := s.egressOf(ctx, w, workspace, r.result.App, r.result.Workload)
			_, err := counted.Write(payload[r.start:r.end])
			done()
			if err != nil {
				return err
			}
			at = r.end
		}
		_, err := w.Write(payload[at:])
		return err
	}
}

func (s *server) CancelTask(ctx context.Context, req CancelTaskRequestObject) (CancelTaskResponseObject, error) {
	ws := workspaceFrom(ctx)
	if err := s.taskInReach(ctx, ws, execution.TaskID(req.Task)); err != nil {
		return nil, err
	}
	task, err := s.owners.Execution.CancelTask(ctx, ws.ID, execution.TaskID(req.Task))
	if err != nil {
		return nil, err
	}
	return CancelTask200JSONResponse(execution.APITask(task)), nil
}

const logHeartbeat = 15 * time.Second

func (s *server) StreamTaskLogs(ctx context.Context, req StreamTaskLogsRequestObject) (StreamTaskLogsResponseObject, error) {
	ws := workspaceFrom(ctx)
	return s.logStream(ctx, ws, execution.LogSource{Kind: execution.LogsOfTask, ID: req.Task},
		req.Params.After, req.Params.Tail, req.Params.Follow)
}

func (s *server) logStream(ctx context.Context, ws identity.Workspace, source execution.LogSource, after *int64, tail *int, follow *bool) (written, error) {
	if err := s.owners.Execution.CheckLogSource(ctx, ws.ID, source); err != nil {
		return nil, err
	}
	query := execution.LogQuery{
		After: pick.Value(after), Tail: pick.Value(tail), Follow: pick.Value(follow), Heartbeat: logHeartbeat,
	}
	return ndjson(s, ctx, logEntryOut, func(emit func([]execution.LogEntry) error) error {
		return s.owners.Execution.StreamLogs(ctx, s.owners.Listener, ws.ID, source, query, emit)
	}, "log stream", "source", source.Kind, "id", source.ID), nil
}

type written func(http.ResponseWriter) error

func (f written) VisitInvokeFunctionResponse(w http.ResponseWriter) error       { return f(w) }
func (f written) VisitGetTaskResultResponse(w http.ResponseWriter) error        { return f(w) }
func (f written) VisitWaitTasksResponse(w http.ResponseWriter) error            { return f(w) }
func (f written) VisitStreamTaskLogsResponse(w http.ResponseWriter) error       { return f(w) }
func (f written) VisitStreamWorkloadLogsResponse(w http.ResponseWriter) error   { return f(w) }
func (f written) VisitStreamWorkloadOutputResponse(w http.ResponseWriter) error { return f(w) }
func (f written) VisitStreamContainerLogsResponse(w http.ResponseWriter) error  { return f(w) }
func (f written) VisitStreamImageBuildLogsResponse(w http.ResponseWriter) error { return f(w) }
func (f written) VisitStreamContainerOutputResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f written) VisitStreamPreviewOutputResponse(w http.ResponseWriter) error { return f(w) }
func (f written) VisitStreamDatabaseLogsResponse(w http.ResponseWriter) error  { return f(w) }
func (f written) VisitListProcessesResponse(w http.ResponseWriter) error       { return f(w) }
func (f written) VisitStartProcessResponse(w http.ResponseWriter) error        { return f(w) }
func (f written) VisitGetProcessResponse(w http.ResponseWriter) error          { return f(w) }
func (f written) VisitKillProcessResponse(w http.ResponseWriter) error         { return f(w) }
func (f written) VisitListContainerFilesResponse(w http.ResponseWriter) error  { return f(w) }
func (f written) VisitDeleteContainerFileResponse(w http.ResponseWriter) error { return f(w) }
func (f written) VisitStatContainerFileResponse(w http.ResponseWriter) error   { return f(w) }
func (f written) VisitDownloadContainerFileResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f written) VisitUploadContainerFileResponse(w http.ResponseWriter) error { return f(w) }
func (f written) VisitFindInContainerFilesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f written) VisitReplaceInContainerFilesResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f written) VisitCreateContainerDirectoryResponse(w http.ResponseWriter) error {
	return f(w)
}
func (f written) VisitDeleteContainerDirectoryResponse(w http.ResponseWriter) error {
	return f(w)
}

const streamWriteTimeout = 30 * time.Second

// ndjsonLines writes newline-delimited JSON to one response. Each write
// extends the write deadline, so a client that stops reading ends the stream.
type ndjsonLines struct {
	w   http.ResponseWriter
	rc  *http.ResponseController
	enc *json.Encoder
}

func startNDJSON(w http.ResponseWriter) ndjsonLines {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	return ndjsonLines{w: w, rc: http.NewResponseController(w), enc: json.NewEncoder(w)}
}

// write sends lines and flushes them; with no lines it sends a blank
// heartbeat line.
func (n ndjsonLines) write(lines ...any) error {
	if err := extendWriteDeadline(n.rc, streamWriteTimeout); err != nil {
		return err
	}
	if len(lines) == 0 {
		if _, err := n.w.Write([]byte("\n")); err != nil {
			return fmt.Errorf("write heartbeat: %w", err)
		}
	}
	for _, line := range lines {
		if err := n.enc.Encode(line); err != nil {
			return fmt.Errorf("write line: %w", err)
		}
	}
	if err := n.rc.Flush(); err != nil {
		return fmt.Errorf("flush lines: %w", err)
	}
	return nil
}

func extendWriteDeadline(rc *http.ResponseController, timeout time.Duration) error {
	err := rc.SetWriteDeadline(time.Now().Add(timeout))
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return fmt.Errorf("extend the write deadline: %w", err)
	}
	return nil
}

func ndjson[E, L any](s *server, ctx context.Context, line func(E) L, stream func(emit func([]E) error) error, what string, attrs ...any) written {
	return func(w http.ResponseWriter) error {
		out := startNDJSON(w)
		if err := out.rc.Flush(); err != nil {
			return nil //nolint:nilerr // The client is gone.
		}
		err := stream(func(batch []E) error {
			lines := make([]any, len(batch))
			for n, entry := range batch {
				lines[n] = line(entry)
			}
			return out.write(lines...)
		})
		if err != nil && ctx.Err() == nil {
			s.logger.WarnContext(ctx, what+" ended early", append(attrs, "error", err)...)
		}
		return nil
	}
}

func logEntryOut(e execution.LogEntry) apitypes.LogEntry {
	return apitypes.LogEntry{
		Id: e.ID, TaskId: uuid.UUID(e.Task), Attempt: e.Attempt,
		Stream: apitypes.LogEntryStream(e.Stream), Data: e.Data, Time: e.Time,
	}
}

func payloadFrom(p apitypes.Payload) (execution.Payload, error) {
	switch p.Encoding {
	case apitypes.PayloadEncodingJson:
		if p.Value == nil {
			return execution.Payload{}, fmt.Errorf("%w: a json payload needs value", errInvalidRequest)
		}
		return execution.Payload{Encoding: execution.EncodingJSON, Data: *p.Value}, nil
	case apitypes.PayloadEncodingCloudpickle:
		if p.Data == nil {
			return execution.Payload{}, fmt.Errorf("%w: a cloudpickle payload needs data", errInvalidRequest)
		}
		return execution.Payload{Encoding: execution.EncodingCloudpickle, Data: *p.Data}, nil
	}
	return execution.Payload{}, fmt.Errorf("%w: unknown encoding %q", errInvalidRequest, p.Encoding)
}

func (s *server) payloadOut(ctx context.Context, task execution.TaskID, p execution.Payload) apitypes.Payload {
	switch p.Encoding {
	case execution.EncodingJSON:
		value := json.RawMessage(p.Data)
		return apitypes.Payload{Encoding: apitypes.PayloadEncodingJson, Value: &value}
	case execution.EncodingCloudpickle:
		data := p.Data
		out := apitypes.Payload{Encoding: apitypes.PayloadEncodingCloudpickle, Data: &data}
		if len(p.Display) > 0 {
			var display apitypes.ResultDisplay
			if err := json.Unmarshal(p.Display, &display); err != nil {
				s.logger.WarnContext(ctx, "drop an unreadable result display", "task", uuid.UUID(task), "error", err)
			} else {
				out.Display = &display
			}
		}
		return out
	}
	return apitypes.Payload{Encoding: apitypes.PayloadEncoding(p.Encoding)}
}

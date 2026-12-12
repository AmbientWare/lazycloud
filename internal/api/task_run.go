package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func (s *server) RunTask(ctx context.Context, req RunTaskRequestObject) (RunTaskResponseObject, error) {
	ws := workspaceFrom(ctx)
	submit, err := s.submitRequest(ctx, ws, req.App, req.Name, []apitypes.TaskInput{req.Body.Input}, req.Body.ReleaseId, req.Body.ParentTaskId)
	if err != nil {
		return nil, err
	}
	tasks, err := s.owners.Execution.Submit(ctx, submit)
	if err != nil {
		return nil, err
	}
	return taskRun{ctx: ctx, server: s, workspace: ws.ID, task: tasks[0], wait: invokeWait(req.Params.WaitSeconds)}, nil
}

type taskRun struct {
	// ctx is the request's context; the generated visitor does not pass one.
	ctx       context.Context // Lives for one response.
	server    *server
	workspace identity.WorkspaceID
	task      execution.Task
	wait      time.Duration
}

func (t taskRun) VisitRunTaskResponse(w http.ResponseWriter) error {
	out := startNDJSON(w)
	admitted := execution.APITask(t.task)
	if err := out.write(apitypes.TaskRunEvent{Task: &admitted}); err != nil {
		return nil
	}
	exec := t.server.owners.Execution
	if t.wait > 0 {
		follow, cancel := context.WithTimeout(t.ctx, t.wait)
		defer cancel()
		err := exec.StreamLogs(follow, t.server.owners.Listener, t.workspace,
			execution.LogSource{Kind: execution.LogsOfTask, ID: uuid.UUID(t.task.ID)},
			execution.LogQuery{Follow: true, Heartbeat: logHeartbeat},
			func(batch []execution.LogEntry) error {
				lines := make([]any, len(batch))
				for n, entry := range batch {
					lines[n] = apitypes.TaskRunEvent{Log: new(logEntryOut(entry))}
				}
				return out.write(lines...)
			})
		if err != nil && follow.Err() == nil {
			t.warn("task run log stream ended early", err)
			return nil
		}
	}
	task, err := exec.GetTask(t.ctx, t.server.owners.Listener, t.workspace, t.task.ID, 0)
	if err != nil {
		if t.ctx.Err() == nil {
			t.warn("task run read the task", err)
		}
		return nil
	}
	final := apitypes.TaskRunEvent{Task: new(execution.APITask(task))}
	if task.Status == execution.TaskSucceeded {
		result, err := exec.TaskResult(t.ctx, t.workspace, task.ID)
		if err != nil {
			t.warn("task run read the result", err)
		} else {
			final.Result = new(t.server.payloadOut(t.ctx, task.ID, result.Payload))
			sent, done := t.server.egressOf(t.ctx, w, t.workspace, result.App, result.Workload)
			defer done()
			out = ndjsonLines{w: sent, rc: out.rc, enc: json.NewEncoder(sent)}
		}
	}
	_ = out.write(final)
	return nil
}

func (t taskRun) warn(msg string, err error) {
	t.server.logger.WarnContext(t.ctx, msg, "task", uuid.UUID(t.task.ID), "error", err)
}

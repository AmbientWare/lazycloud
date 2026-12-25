package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/runtimes"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

var (
	// ErrNotFound means the function or task does not exist in the
	// workspace.
	ErrNotFound        error = &apitypes.Error{Code: apitypes.NotFound, Message: "not found"}
	ErrSystemContainer error = &apitypes.Error{Code: apitypes.Conflict, Message: "the container runs a database; manage it as a database"}
	// ErrNotAccepting means the function is stopped, so it admits no tasks.
	ErrNotAccepting error = &apitypes.Error{Code: apitypes.Conflict, Message: "the function is stopped"}
	// ErrPayloadTooLarge means an input or result exceeds MaxPayloadBytes.
	ErrPayloadTooLarge = errors.New("payload exceeds 16 MiB")
	// ErrInvalidSubmit marks a submit the schema cannot reject.
	ErrInvalidSubmit = errors.New("invalid submit")
)

// HoldWorkspaceImages keeps the images of newly admitted work until the
// transaction makes that work visible to image deletion.
func HoldWorkspaceImages(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, specs ...apitypes.WorkloadSpec) error {
	p := MissingWorkspaceImageParams{WorkspaceID: uuid.UUID(workspace)}
	for _, spec := range specs {
		if id := spec.Image.ImageId; id != nil {
			p.ImageIds = append(p.ImageIds, *id)
			p.Refs = append(p.Refs, pick.Value(spec.Image.Reference))
		}
	}
	if len(p.ImageIds) == 0 {
		return nil
	}
	id, err := New(tx).MissingWorkspaceImage(ctx, p)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("hold workspace images: %w", err)
	}
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("image %s is no longer available in this workspace. Resolve the image and deploy again", id)}
}

// TaskInput is one task's arguments and the upstream tasks whose results
// the arguments refer to.
type TaskInput struct {
	Payload
	DependsOn []TaskID
}

// SubmitRequest admits one task per input.
type SubmitRequest struct {
	Workspace identity.WorkspaceID
	App       string
	Function  string
	// Release targets a release of the function instead of its active one.
	Release *uuid.UUID
	// Parent is the running task that spawns these. The root of their call
	// graph is read from the parent's row.
	Parent *TaskID
	// ScheduledFor is the cron occurrence admitting the task. One task
	// exists per occurrence.
	ScheduledFor *time.Time
	// SubmittedBy is the user whose request admits the tasks. Tasks a task
	// spawns, admitted by no user's request, carry their root's.
	SubmittedBy  *identity.UserID
	Inputs       []TaskInput
	GrantPickled Grant
}

// Grant refuses a calling container the release with spec, whose image was
// built with buildSecrets. Admission calls it inside its transaction.
type Grant func(spec apitypes.WorkloadSpec, buildSecrets []string) error

// Submit admits every input or none. A task whose
// upstream tasks have not all succeeded waits until they do; one whose
// upstream already failed fails at once, as do all of them when RetryStarts
// holds the release after a failed start.
func (e *Execution) Submit(ctx context.Context, req SubmitRequest) ([]Task, error) {
	ctx, span := telemetry.Start(ctx, "execution.submit", trace.WithAttributes(attribute.Int("lazycloud.tasks", len(req.Inputs))))
	defer span.End()
	var tasks []Task
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		var err error
		tasks, err = e.SubmitInTx(ctx, tx, req)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("submit: %w", err)
	}
	return tasks, nil
}

// SubmitInTx admits req inside tx, so a caller can commit the admission with
// its own facts, such as a schedule's next occurrence.
func (e *Execution) SubmitInTx(ctx context.Context, tx pgx.Tx, req SubmitRequest) ([]Task, error) {
	encodings := make([]string, len(req.Inputs))
	data := make([][]byte, len(req.Inputs))
	var upstream []uuid.UUID
	for n, input := range req.Inputs {
		if len(input.Data) > MaxPayloadBytes {
			return nil, ErrPayloadTooLarge
		}
		if len(input.DependsOn) > MaxDependencies {
			return nil, fmt.Errorf("%w: an input names more than %d upstream tasks", ErrInvalidSubmit, MaxDependencies)
		}
		if len(input.DependsOn) > 0 && input.Encoding == EncodingJSON {
			return nil, fmt.Errorf("%w: input %d names upstream tasks, whose results JSON arguments cannot refer to", ErrInvalidSubmit, n)
		}
		encodings[n] = string(input.Encoding)
		data[n] = input.Data
		for _, dep := range input.DependsOn {
			upstream = append(upstream, uuid.UUID(dep))
		}
	}
	slices.SortFunc(upstream, compareUUID)
	upstream = slices.Compact(upstream)

	var tasks []Task
	err := func() error {
		q := e.queries.WithTx(tx)
		fn, err := q.LockFunctionForSubmit(ctx, LockFunctionForSubmitParams{
			WorkspaceID: uuid.UUID(req.Workspace), AppName: req.App, Name: req.Function, ReleaseID: req.Release,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("lock function: %w", err)
		}
		if err := submitRefusal(fn, req.Release != nil); err != nil {
			return err
		}
		spec := fn.Spec
		if err := checkReadable(spec, req.Inputs); err != nil {
			return err
		}
		if req.GrantPickled != nil && slices.ContainsFunc(req.Inputs, func(i TaskInput) bool { return i.Encoding == EncodingCloudpickle }) {
			if err := req.GrantPickled(spec, fn.BuildSecrets); err != nil {
				return err
			}
		}
		if req.Release != nil {
			if err := HoldWorkspaceImages(ctx, tx, req.Workspace, spec); err != nil {
				return err
			}
		}
		if fn.Version == nil {
			if err := compute.CheckMachineRuns(ctx, tx, uuid.UUID(req.Workspace), spec); err != nil {
				return err
			}
		}
		limit := 0
		if spec.MaxPendingTasks != nil {
			limit = *spec.MaxPendingTasks
		}
		queued, err := q.CountQueuedTasks(ctx, fn.ID)
		if err != nil {
			return fmt.Errorf("count queued tasks: %w", err)
		}
		if int(queued)+len(req.Inputs) > limit {
			return &apitypes.Error{Code: apitypes.TooManyPendingTasks, Message: fmt.Sprintf("%d queued and %d submitted tasks exceed max_pending_tasks %d", queued, len(req.Inputs), limit)}
		}
		live, err := q.CountLiveReleaseContainers(ctx, fn.ReleaseID)
		if err != nil {
			return fmt.Errorf("count live containers: %w", err)
		}
		admit := billing.DeclaredBy(&spec.Resources, spec.Placement, spec.Autoscaler).Request(uuid.UUID(req.Workspace))
		admit.Cold = live == 0
		if _, err := billing.Admit(ctx, tx, admit); err != nil {
			return err
		}
		retries, err := RetryStarts(ctx, tx, []uuid.UUID{fn.ReleaseID})
		if err != nil {
			return err
		}
		held := retries[fn.ReleaseID]

		var parent, root *uuid.UUID
		submitter := (*uuid.UUID)(req.SubmittedBy)
		if req.Parent != nil {
			row, err := q.ParentTask(ctx, ParentTaskParams{ID: uuid.UUID(*req.Parent), WorkspaceID: uuid.UUID(req.Workspace)})
			if errors.Is(err, pgx.ErrNoRows) {
				return unknownTask("parent", *req.Parent)
			}
			if err != nil {
				return fmt.Errorf("read parent task: %w", err)
			}
			parent, root = &row.ID, row.RootTaskID
			if root == nil {
				root = &row.ID
			}
			if submitter == nil {
				submitter = row.SubmittedBy
			}
		}

		statuses, err := e.lockUpstreamInIDOrder(ctx, q, req.Workspace, upstream)
		if err != nil {
			return err
		}
		unmet := make([]int32, len(req.Inputs))
		var doomed, tooLarge []int
		for n, input := range req.Inputs {
			failed := false
			size := int64(len(input.Data))
			for _, dep := range uniqueTasks(input.DependsOn) {
				upstream := statuses[uuid.UUID(dep)]
				switch upstream.status {
				case TaskQueued, TaskRunning:
					unmet[n]++
				case TaskFailed, TaskCancelled:
					failed = true
				case TaskSucceeded:
					size += upstream.resultBytes
				}
			}
			switch {
			case failed:
				doomed = append(doomed, n)
			case unmet[n] == 0 && size > MaxDependentInputBytes:
				tooLarge = append(tooLarge, n)
			}
		}

		rows, err := q.InsertTasks(ctx, InsertTasksParams{
			Encodings:    encodings,
			Data:         data,
			Unmet:        unmet,
			WorkspaceID:  uuid.UUID(req.Workspace),
			WorkloadID:   fn.ID,
			ReleaseID:    fn.ReleaseID,
			MaxAttempts:  arith.ClampInt32(RetryPolicyOf(spec).MaxAttempts),
			ParentTaskID: parent,
			RootTaskID:   root,
			ScheduledFor: req.ScheduledFor,
			Traceparent:  telemetry.StoredTraceParent(ctx),
			SubmittedBy:  submitter,
		})
		if err != nil {
			return fmt.Errorf("insert tasks: %w", err)
		}
		if err := recordDependencies(ctx, q, req.Inputs, rows); err != nil {
			return err
		}
		tasks = make([]Task, len(rows))
		for n, row := range rows {
			tasks[n] = Task{
				ID: TaskID(row.ID), App: fn.AppName, Function: fn.Name, Release: fn.ReleaseID, Version: fn.Version,
				Status: TaskQueued, MaxAttempts: RetryPolicyOf(spec).MaxAttempts, Parent: (*TaskID)(parent), Root: TaskID(row.ID),
				ScheduledFor: req.ScheduledFor, SubmittedBy: (*identity.UserID)(submitter), CreatedAt: row.CreatedAt,
			}
			if root != nil {
				tasks[n].Root = TaskID(*root)
			}
		}
		failNew := func(indexes []int, failure Failure) error {
			if len(indexes) == 0 {
				return nil
			}
			ids := make([]uuid.UUID, len(indexes))
			releases := make([]uuid.UUID, len(indexes))
			for n, i := range indexes {
				ids[n], releases[n] = rows[i].ID, fn.ReleaseID
				tasks[i].Status = TaskFailed
				tasks[i].Failure = &failure
			}
			return e.failQueued(ctx, tx, ids, releases, failure, dependentsCovered)
		}
		if held != nil {
			all := make([]int, len(rows))
			for n := range all {
				all[n] = n
			}
			if err := failNew(all, *held); err != nil {
				return err
			}
		} else {
			if err := failNew(doomed, Failure{Kind: FailureDependencyFailed, Message: "an upstream task failed or was cancelled"}); err != nil {
				return err
			}
			if err := failNew(tooLarge, dependenciesTooLarge()); err != nil {
				return err
			}
		}
		if err := database.Notify(ctx, tx, database.ChannelExecution, fn.ReleaseID.String()); err != nil {
			return err
		}
		if err := database.Notify(ctx, tx, database.ChannelClaim, fn.ReleaseID.String()); err != nil {
			return err
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	return tasks, nil
}

func checkReadable(spec apitypes.WorkloadSpec, inputs []TaskInput) error {
	kind := pick.Value(spec.Runtime)
	for n, input := range inputs {
		if !runtimes.Reads(kind, apitypes.PayloadEncoding(input.Encoding)) {
			return apitypes.Invalid("input %d is %s, which its runtime %q cannot read; send the arguments as JSON", n, input.Encoding, kind)
		}
	}
	return nil
}

func submitRefusal(fn LockFunctionForSubmitRow, named bool) error {
	if named {
		return NamedReleaseRefusal(ReleaseKindOf(fn.Version, fn.Preview), fn.PreviewLive, fn.AppName, fn.AppState, fn.DesiredState, ErrNotAccepting)
	}
	return Refusal(fn.AppName, fn.AppState, fn.DesiredState, ErrNotAccepting)
}

type ReleaseKind int

const (
	ReleaseDeployed ReleaseKind = iota
	ReleasePreview
	ReleaseWorkingTree
)

func ReleaseKindOf(version *int, preview bool) ReleaseKind {
	switch {
	case preview:
		return ReleasePreview
	case version == nil:
		return ReleaseWorkingTree
	}
	return ReleaseDeployed
}

// NamedReleaseRefusal is why a release a caller names by id takes no new
// work, or nil: a preview takes it while its lease lives, a working tree
// until its app or workload is deleted, and a deployed version as Refusal
// decides.
func NamedReleaseRefusal(kind ReleaseKind, previewLive bool, app, appState, desiredState string, stopped error) error {
	switch kind {
	case ReleasePreview:
		if previewLive {
			return nil
		}
		return stopped
	case ReleaseWorkingTree:
		if appState != "deleted" && desiredState != "deleted" {
			return nil
		}
		return stopped
	case ReleaseDeployed:
	}
	return Refusal(app, appState, desiredState, stopped)
}

// Refusal is why a workload of app takes no new work, or nil while it and
// its app are active. An active workload of a paused app is refused for the
// pause, naming the command that resumes the app; any other is refused as
// stopped, which the caller words.
func Refusal(app, appState, desiredState string, stopped error) error {
	switch {
	case appState == "active" && desiredState == "active":
		return nil
	case appState == "paused" && desiredState == "active":
		return appPaused(app)
	}
	return stopped
}

func appPaused(app string) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: fmt.Sprintf("the app is paused; resume it with `lazycloud app resume %s`", app)}
}

func (e *Execution) lockUpstreamInIDOrder(ctx context.Context, q *Queries, workspace identity.WorkspaceID, upstream []uuid.UUID) (map[uuid.UUID]upstreamState, error) {
	if len(upstream) == 0 {
		return nil, nil
	}
	rows, err := q.LockUpstreamTasks(ctx, LockUpstreamTasksParams{Ids: upstream, WorkspaceID: uuid.UUID(workspace)})
	if err != nil {
		return nil, fmt.Errorf("lock upstream tasks: %w", err)
	}
	statuses := make(map[uuid.UUID]upstreamState, len(rows))
	for _, row := range rows {
		statuses[row.ID] = upstreamState{status: TaskStatus(row.Status), resultBytes: row.ResultBytes}
	}
	for _, id := range upstream {
		if _, ok := statuses[id]; !ok {
			return nil, unknownTask("upstream", TaskID(id))
		}
	}
	return statuses, nil
}

type upstreamState struct {
	status      TaskStatus
	resultBytes int64
}

func uniqueTasks(ids []TaskID) []TaskID {
	seen := make(map[TaskID]bool, len(ids))
	out := ids[:0:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func recordDependencies(ctx context.Context, q *Queries, inputs []TaskInput, rows []InsertTasksRow) error {
	var tasks, upstream []uuid.UUID
	for n, input := range inputs {
		for _, dep := range uniqueTasks(input.DependsOn) {
			tasks = append(tasks, rows[n].ID)
			upstream = append(upstream, uuid.UUID(dep))
		}
	}
	if len(tasks) == 0 {
		return nil
	}
	if err := q.InsertDependencies(ctx, InsertDependenciesParams{TaskIds: tasks, DependsOn: upstream}); err != nil {
		return fmt.Errorf("insert dependencies: %w", err)
	}
	return nil
}

func compareUUID(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }

func unknownTask(role string, task TaskID) error {
	return apitypes.Invalid("%s task %s is not in the workspace", role, task)
}

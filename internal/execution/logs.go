package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// LogStream names a task output stream.
type LogStream string

const (
	LogStdout LogStream = "stdout"
	LogStderr LogStream = "stderr"
	LogSystem LogStream = "system"
)

// LogLine is output a host reports for an attempt.
type LogLine struct {
	Attempt AttemptID
	Stream  LogStream
	Data    string
	Time    time.Time
}

// LogEntry is a stored log line. Task is nil for a line a container wrote
// outside a task.
type LogEntry struct {
	ID     int64
	Task   *LogTask
	Stream LogStream
	Data   string
	Time   time.Time
}

// LogTask names the task attempt that wrote a line.
type LogTask struct {
	ID      TaskID
	Attempt int
}

// AppendLogs stores lines in order in one statement. Lines for attempts that
// do not run on container, or a container not assigned to host, are dropped.
// Followers of each task, of the workload and of the container wake on
// commit.
func (e *Execution) AppendLogs(ctx context.Context, host compute.HostID, container ContainerID, lines []LogLine) error {
	if len(lines) == 0 {
		return nil
	}
	params := InsertLogsParams{
		AttemptIds:  make([]uuid.UUID, len(lines)),
		Streams:     make([]string, len(lines)),
		Data:        make([]string, len(lines)),
		LoggedAt:    make([]time.Time, len(lines)),
		ContainerID: uuid.UUID(container),
		HostID:      host.Ref(),
	}
	for n, line := range lines {
		params.AttemptIds[n] = uuid.UUID(line.Attempt)
		params.Streams[n] = string(line.Stream)
		// PostgreSQL text cannot hold NUL.
		params.Data[n] = strings.ReplaceAll(line.Data, "\x00", "�")
		params.LoggedAt[n] = line.Time
	}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		retention, err := logRetention(ctx, tx, container)
		if err != nil {
			return err
		}
		params.RetentionSeconds = retention.Seconds()
		rows, err := e.queries.WithTx(tx).InsertLogs(ctx, params)
		if err != nil {
			return fmt.Errorf("insert logs: %w", err)
		}
		if len(rows) == 0 {
			return nil
		}
		tasks := make([]string, len(rows))
		followers := []string{container.String()}
		for n, row := range rows {
			tasks[n] = row.TaskID.String()
			if n == 0 || row.WorkloadID != rows[0].WorkloadID {
				followers = append(followers, row.WorkloadID.String())
			}
		}
		if err := database.NotifyAll(ctx, tx, database.ChannelTask, tasks); err != nil {
			return err
		}
		return database.NotifyAll(ctx, tx, database.ChannelLogs, followers)
	})
	if err != nil {
		return fmt.Errorf("append logs: %w", err)
	}
	return nil
}

// logRetention is how long a line the container writes now is kept: the
// retention of its workspace's plan. A container that is gone has none, and
// its lines are dropped.
func logRetention(ctx context.Context, tx pgx.Tx, container ContainerID) (time.Duration, error) {
	workspace, err := New(tx).ContainerWorkspace(ctx, uuid.UUID(container))
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read the container's workspace: %w", err)
	}
	return billing.Retention(ctx, tx, workspace)
}

// PruneLogs deletes up to limit task log lines and limit container output
// lines whose retention has ended, the earliest first, and returns the
// larger count.
func (e *Execution) PruneLogs(ctx context.Context, limit int) (int, error) {
	tasks, err := e.queries.PruneTaskLogs(ctx, arith.ClampInt32(limit))
	if err != nil {
		return 0, fmt.Errorf("prune task logs: %w", err)
	}
	output, err := e.queries.PruneContainerLogs(ctx, arith.ClampInt32(limit))
	if err != nil {
		return 0, fmt.Errorf("prune container output: %w", err)
	}
	return int(max(tasks, output)), nil
}

// LogSourceKind selects whose lines a log stream reads.
type LogSourceKind string

const (
	LogsOfTask      LogSourceKind = "task"
	LogsOfWorkload  LogSourceKind = "workload"
	LogsOfContainer LogSourceKind = "container"
)

// LogSource names the task, workload or container whose lines to stream. A
// function's lines are its tasks'; any other workload runs no task, so its
// lines, and its containers', are their output.
type LogSource struct {
	Kind LogSourceKind
	ID   uuid.UUID
	// output is resolved by StreamLogs.
	output bool
}

// LogQuery is where a log stream starts and whether it follows.
type LogQuery struct {
	// After starts after this entry id.
	After int64
	// Tail, when above zero, starts at the last Tail stored entries if
	// that is later than After.
	Tail   int
	Follow bool
	// Heartbeat is the longest a followed stream stays silent; it emits an
	// empty batch then.
	Heartbeat time.Duration
}

const logBatch = 500

const rereadUnsettledAfter = 50 * time.Millisecond

// logPosition is a position in (writer, id) order. Writers commit identity
// values out of order, but a transaction that commits after a read has a
// writer at or above the oldest one that was running, so it sorts after
// every settled line the read returned.
type logPosition struct {
	writer int64
	id     int64
}

func (c logPosition) less(o logPosition) bool {
	return c.writer < o.writer || (c.writer == o.writer && c.id < o.id)
}

// StreamLogs passes the source's log entries to emit in batches, in commit
// order. Without follow it ends once the settled entries are drained. A
// followed task stream ends when the task is terminal and drained, a
// container stream when the container has stopped and is drained, and a
// workload stream only when ctx ends. It returns ErrNotFound before
// emitting anything for a source outside the workspace.
func (e *Execution) StreamLogs(ctx context.Context, listener *database.Listener, workspace identity.WorkspaceID, source LogSource, query LogQuery, emit func([]LogEntry) error) error {
	var wake <-chan struct{}
	var idle *time.Timer
	if query.Follow {
		channel := database.ChannelLogs
		if source.Kind == LogsOfTask {
			channel = database.ChannelTask
		}
		var cancel func()
		wake, cancel = listener.Subscribe(channel, source.ID.String())
		defer cancel()
		idle = time.NewTimer(query.Heartbeat)
		defer idle.Stop()
	}
	finishedBeforeRead, output, err := e.logSourceState(ctx, workspace, source)
	if err != nil {
		return err
	}
	source.output = output
	cursor, err := e.startCursor(ctx, source, query)
	if err != nil {
		return err
	}
	send := func(batch []LogEntry) error {
		if err := emit(batch); err != nil {
			return err
		}
		if idle != nil {
			idle.Reset(query.Heartbeat)
		}
		return nil
	}
	settleBy := time.Now().Add(e.LogSettle)
	for {
		page, err := e.drainLogs(ctx, source, cursor, send)
		if err != nil {
			return err
		}
		cursor = page.cursor
		if !query.Follow {
			if !page.unsettled || time.Now().After(settleBy) {
				return nil
			}
			if !hostproto.Sleep(ctx, rereadUnsettledAfter) {
				return nil
			}
			continue
		}
		if finishedBeforeRead && !page.unsettled {
			return nil
		}
		var retry <-chan time.Time
		if page.unsettled {
			retry = time.After(rereadUnsettledAfter)
		}
		select {
		case <-wake:
		case <-retry:
		case <-idle.C:
			if err := send(nil); err != nil {
				return err
			}
		case <-ctx.Done():
			return nil
		}
		if finishedBeforeRead, _, err = e.logSourceState(ctx, workspace, source); err != nil {
			return err
		}
	}
}

type logPage struct {
	cursor    logPosition
	unsettled bool
}

func (e *Execution) drainLogs(ctx context.Context, source LogSource, cursor logPosition, send func([]LogEntry) error) (logPage, error) {
	page := logPage{cursor: cursor}
	for {
		rows, err := e.logRows(ctx, source, page.cursor)
		if err != nil {
			return page, err
		}
		batch := make([]LogEntry, 0, len(rows))
		for _, row := range rows {
			if !row.settled {
				page.unsettled = true
				break
			}
			batch = append(batch, row.entry)
			page.cursor = logPosition{writer: row.writer, id: row.entry.ID}
		}
		if len(batch) > 0 {
			if err := send(batch); err != nil {
				return page, err
			}
		}
		if page.unsettled || len(rows) < logBatch {
			return page, nil
		}
	}
}

func (e *Execution) startCursor(ctx context.Context, source LogSource, query LogQuery) (logPosition, error) {
	cursor := logPosition{id: query.After}
	if query.After > 0 && !source.output {
		writer, err := e.queries.LogCursor(ctx, query.After)
		switch {
		case err == nil:
			cursor.writer = writer
		case !errors.Is(err, pgx.ErrNoRows):
			return logPosition{}, fmt.Errorf("read log cursor: %w", err)
		}
	}
	if query.Tail <= 0 {
		return cursor, nil
	}
	n := arith.ClampInt32(min(query.Tail, database.MaxPage))
	var tail logPosition
	var err error
	switch {
	case source.output && source.Kind == LogsOfWorkload:
		tail.id, err = e.queries.WorkloadOutputTail(ctx, WorkloadOutputTailParams{WorkloadID: &source.ID, Tail: n})
	case source.output:
		tail.id, err = e.queries.ContainerOutputTail(ctx, ContainerOutputTailParams{ContainerID: source.ID, Tail: n})
	case source.Kind == LogsOfTask:
		var row TaskLogTailRow
		row, err = e.queries.TaskLogTail(ctx, TaskLogTailParams{Key: source.ID, Tail: n})
		tail = logPosition{writer: row.Writer, id: row.ID}
	case source.Kind == LogsOfWorkload:
		var row WorkloadLogTailRow
		row, err = e.queries.WorkloadLogTail(ctx, WorkloadLogTailParams{Key: source.ID, Tail: n})
		tail = logPosition{writer: row.Writer, id: row.ID}
	default:
		var row ContainerLogTailRow
		row, err = e.queries.ContainerLogTail(ctx, ContainerLogTailParams{Key: source.ID, Tail: n})
		tail = logPosition{writer: row.Writer, id: row.ID}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return cursor, nil
	}
	if err != nil {
		return logPosition{}, fmt.Errorf("read log tail: %w", err)
	}
	tail.id--
	if cursor.less(tail) {
		return tail, nil
	}
	return cursor, nil
}

// logRow is a line in a source's (writer, id) order. Container output has
// one writer per container and is always settled.
type logRow struct {
	entry   LogEntry
	writer  int64
	settled bool
}

func taskLogRow(row TaskLogsAfterRow) logRow {
	return logRow{
		entry: LogEntry{
			ID: row.ID, Task: &LogTask{ID: TaskID(row.TaskID), Attempt: int(row.Attempt)},
			Stream: LogStream(row.Stream), Data: row.Data, Time: row.LoggedAt,
		},
		writer: row.Writer, settled: row.Settled,
	}
}

func outputRows(lines []ContainerLog, err error) ([]logRow, error) {
	rows := make([]logRow, len(lines))
	for n, line := range lines {
		rows[n] = logRow{
			entry:   LogEntry{ID: line.ID, Stream: LogStream(line.Stream), Data: line.Data, Time: line.LoggedAt},
			settled: true,
		}
	}
	return rows, err
}

func (e *Execution) logRows(ctx context.Context, source LogSource, cursor logPosition) ([]logRow, error) {
	var rows []logRow
	var err error
	switch {
	case source.output && source.Kind == LogsOfWorkload:
		rows, err = outputRows(e.queries.WorkloadOutputAfter(ctx, WorkloadOutputAfterParams{
			WorkloadID: &source.ID, After: cursor.id, MaxEntries: logBatch,
		}))
	case source.output:
		rows, err = outputRows(e.queries.ContainerOutputAfter(ctx, ContainerOutputAfterParams{
			ContainerID: source.ID, After: cursor.id, MaxEntries: logBatch,
		}))
	case source.Kind == LogsOfTask:
		var r []TaskLogsAfterRow
		r, err = e.queries.TaskLogsAfter(ctx, TaskLogsAfterParams{
			Key: source.ID, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: logBatch,
		})
		for _, row := range r {
			rows = append(rows, taskLogRow(row))
		}
	case source.Kind == LogsOfWorkload:
		var r []WorkloadLogsAfterRow
		r, err = e.queries.WorkloadLogsAfter(ctx, WorkloadLogsAfterParams{
			Key: source.ID, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: logBatch,
		})
		for _, row := range r {
			rows = append(rows, taskLogRow(TaskLogsAfterRow(row)))
		}
	default:
		var r []ContainerLogsAfterRow
		r, err = e.queries.ContainerLogsAfter(ctx, ContainerLogsAfterParams{
			Key: source.ID, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: logBatch,
		})
		for _, row := range r {
			rows = append(rows, taskLogRow(TaskLogsAfterRow(row)))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}
	return rows, nil
}

// CheckLogSource returns ErrNotFound unless the source belongs to the
// workspace.
func (e *Execution) CheckLogSource(ctx context.Context, workspace identity.WorkspaceID, source LogSource) error {
	_, _, err := e.logSourceState(ctx, workspace, source)
	return err
}

// logSourceState reports whether the source will write no more lines and
// whether its lines are container output.
func (e *Execution) logSourceState(ctx context.Context, workspace identity.WorkspaceID, source LogSource) (finished, output bool, err error) {
	switch source.Kind {
	case LogsOfTask:
		var status string
		status, err = e.queries.TaskStatus(ctx, TaskStatusParams{ID: source.ID, WorkspaceID: uuid.UUID(workspace)})
		finished = TaskStatus(status).Terminal()
	case LogsOfWorkload:
		output, err = e.queries.WorkloadInWorkspace(ctx, WorkloadInWorkspaceParams{ID: source.ID, WorkspaceID: uuid.UUID(workspace)})
	case LogsOfContainer:
		var row ContainerStateInWorkspaceRow
		row, err = e.queries.ContainerStateInWorkspace(ctx, ContainerStateInWorkspaceParams{ID: source.ID, WorkspaceID: uuid.UUID(workspace)})
		finished, output = ContainerState(row.State) == ContainerStopped, row.Output
	default:
		return false, false, fmt.Errorf("unknown log source %q", source.Kind)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, ErrNotFound
	}
	if err != nil {
		return false, false, fmt.Errorf("read log source: %w", err)
	}
	return finished, output, nil
}

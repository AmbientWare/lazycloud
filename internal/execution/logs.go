package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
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

// LogEntry is a stored log line.
type LogEntry struct {
	ID        int64
	Task      TaskID
	Container ContainerID
	Attempt   int
	Stream    LogStream
	Data      string
	Time      time.Time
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

const (
	pruneTasks = 1000
	pruneLines = 10_000
)

// PruneLogs deletes the task log lines and container output the workspaces'
// plans no longer keep, a bounded batch of each per retention: kept groups
// the workspaces by retention. A task's lines go together once the task
// ended longer ago than the retention; an output line goes once it was
// written longer ago. more reports that a batch was full, so another call
// has work.
func (e *Execution) PruneLogs(ctx context.Context, kept map[time.Duration][]uuid.UUID) (more bool, err error) {
	for retention, workspaces := range kept {
		tasks, err := e.queries.PruneTaskLogs(ctx, PruneTaskLogsParams{
			WorkspaceIds: workspaces, RetentionSeconds: retention.Seconds(), MaxTasks: pruneTasks,
		})
		if err != nil {
			return false, fmt.Errorf("prune task logs: %w", err)
		}
		lines, err := e.queries.PruneContainerLogs(ctx, PruneContainerLogsParams{
			WorkspaceIds: workspaces, RetentionSeconds: retention.Seconds(), MaxRows: pruneLines,
		})
		if err != nil {
			return false, fmt.Errorf("prune container output: %w", err)
		}
		more = more || tasks == pruneTasks || lines == pruneLines
	}
	unowned, err := e.queries.PruneUnownedContainerLogs(ctx, pruneLines)
	if err != nil {
		return false, fmt.Errorf("prune container output: %w", err)
	}
	return more || unowned == pruneLines, nil
}

// LogSourceKind selects whose lines a log stream reads.
type LogSourceKind string

const (
	LogsOfTask      LogSourceKind = "task"
	LogsOfWorkload  LogSourceKind = "workload"
	LogsOfContainer LogSourceKind = "container"
)

// LogSource names the task, workload or container whose lines to stream.
type LogSource struct {
	Kind LogSourceKind
	ID   uuid.UUID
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
	// empty batch then, and at once when it has nothing to start with.
	Heartbeat time.Duration
}

// LogPage is the most lines one read of a log returns; IDOrderedLines.After
// reads that many.
const LogPage = 500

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
	channel := database.ChannelLogs
	if source.Kind == LogsOfTask {
		channel = database.ChannelTask
	}
	return streamLines(ctx, listener, e.LogSettle, query, lineReader[LogEntry]{
		channel: channel,
		key:     source.ID,
		finished: func(ctx context.Context) (bool, error) {
			return e.logSourceFinished(ctx, workspace, source)
		},
		writerOf: e.queries.LogCursor,
		tail: func(ctx context.Context, n int32) (logPosition, error) {
			return e.logTail(ctx, source, n)
		},
		after: func(ctx context.Context, cursor logPosition) ([]storedLine[LogEntry], error) {
			return e.logLines(ctx, source, cursor)
		},
	}, emit)
}

// StreamWorkloadOutput passes what the workload's containers printed, during
// attempts too, to emit in batches, in commit order, as StreamLogs does a
// workload's task lines: each container writes its own batches, so two of
// them commit out of id order.
func (e *Execution) StreamWorkloadOutput(ctx context.Context, listener *database.Listener, workspace identity.WorkspaceID, workload uuid.UUID, query LogQuery, emit func([]ContainerLogEntry) error) error {
	return e.StreamWorkloadOutputUntil(ctx, listener, workload, query, func(ctx context.Context) (bool, error) {
		return e.logSourceFinished(ctx, workspace, LogSource{Kind: LogsOfWorkload, ID: workload})
	}, emit)
}

// StreamWorkloadOutputUntil leaves it to the caller's finished to check that
// the workload is the workspace's.
func (e *Execution) StreamWorkloadOutputUntil(ctx context.Context, listener *database.Listener, workload uuid.UUID, query LogQuery, finished func(context.Context) (bool, error), emit func([]ContainerLogEntry) error) error {
	return streamLines(ctx, listener, e.LogSettle, query, lineReader[ContainerLogEntry]{
		channel:  database.ChannelLogs,
		key:      workload,
		finished: finished,
		writerOf: e.queries.OutputCursor,
		tail: func(ctx context.Context, n int32) (logPosition, error) {
			row, err := e.queries.WorkloadOutputTail(ctx, WorkloadOutputTailParams{WorkloadID: workload, Tail: n})
			return logPosition{writer: row.Writer, id: row.ID}, err
		},
		after: func(ctx context.Context, cursor logPosition) ([]storedLine[ContainerLogEntry], error) {
			rows, err := e.queries.WorkloadOutputAfter(ctx, WorkloadOutputAfterParams{
				WorkloadID: workload, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: LogPage,
			})
			return outputLines(rows, WorkloadOutputAfterRow.line), err
		},
	}, emit)
}

func outputLines[R any](rows []R, line func(R) storedLine[ContainerLogEntry]) []storedLine[ContainerLogEntry] {
	lines := make([]storedLine[ContainerLogEntry], len(rows))
	for n, row := range rows {
		lines[n] = line(row)
	}
	return lines
}

func (r PreviewOutputAfterRow) line() storedLine[ContainerLogEntry] {
	return storedLine[ContainerLogEntry]{
		entry: ContainerLogEntry{ID: r.ID, Container: ContainerID(r.ContainerID), Stream: LogStream(r.Stream), Data: r.Data, Time: r.LoggedAt},
		at:    logPosition{writer: r.Writer, id: r.ID}, settled: r.Settled,
	}
}

func (r WorkloadOutputAfterRow) line() storedLine[ContainerLogEntry] {
	return PreviewOutputAfterRow(r).line()
}

func (r ContainerOutputAfterRow) line() storedLine[ContainerLogEntry] {
	return PreviewOutputAfterRow(r).line()
}

// storedLine is an entry at its position in its source's (writer, id) order.
// Readers stop at the first unsettled line: its writer is not below the
// oldest running transaction, so an earlier line may still commit.
type storedLine[E any] struct {
	entry   E
	at      logPosition
	settled bool
}

type lineReader[E any] struct {
	channel      database.Channel
	key          uuid.UUID
	finishedOn   database.Channel
	pollFinished time.Duration
	finished     func(context.Context) (bool, error)
	writerOf     func(ctx context.Context, id int64) (int64, error)
	tail         func(ctx context.Context, n int32) (logPosition, error)
	after        func(context.Context, logPosition) ([]storedLine[E], error)
}

// IDOrderedLines is a source of lines whose ids follow the order they
// commit in, as one writer's do, so a read never waits for them to settle.
type IDOrderedLines[E any] struct {
	// Channel announces new lines with Key as the payload, and FinishedOn,
	// when set, the source finishing.
	Channel, FinishedOn database.Channel
	Key                 uuid.UUID
	// Finished reports whether the source writes no more lines.
	Finished func(context.Context) (bool, error)
	// After reads at most a page of lines after an id, in id order.
	After func(ctx context.Context, after int64) ([]E, error)
	ID    func(E) int64
}

// Stream passes the lines after query.After to emit in batches. Without
// follow it ends once they are read; with follow it ends when the source
// finished before a read that drained it, or when ctx ends, and emits an
// empty batch at once while there are no lines and whenever query.Heartbeat
// passes without one. Tail is not read.
func (l IDOrderedLines[E]) Stream(ctx context.Context, listener *database.Listener, query LogQuery, emit func([]E) error) error {
	query.Tail = 0
	return streamLines(ctx, listener, 0, query, l.reader(), emit)
}

func (l IDOrderedLines[E]) reader() lineReader[E] {
	return lineReader[E]{
		channel: l.Channel, key: l.Key, finishedOn: l.FinishedOn, finished: l.Finished,
		writerOf: func(context.Context, int64) (int64, error) { return 0, nil },
		after: func(ctx context.Context, cursor logPosition) ([]storedLine[E], error) {
			entries, err := l.After(ctx, cursor.id)
			lines := make([]storedLine[E], len(entries))
			for n, entry := range entries {
				lines[n] = storedLine[E]{entry: entry, at: logPosition{id: l.ID(entry)}, settled: true}
			}
			return lines, err
		},
	}
}

func streamLines[E any](ctx context.Context, listener *database.Listener, settle time.Duration, query LogQuery, r lineReader[E], emit func([]E) error) error {
	var wake, finishing <-chan struct{}
	var idle *time.Timer
	var poll <-chan time.Time
	if query.Follow {
		var cancel func()
		wake, cancel = listener.Subscribe(r.channel, r.key.String())
		defer cancel()
		if r.finishedOn != "" {
			finishing, cancel = listener.Subscribe(r.finishedOn, r.key.String())
			defer cancel()
		}
		if r.pollFinished > 0 {
			ticker := time.NewTicker(r.pollFinished)
			defer ticker.Stop()
			poll = ticker.C
		}
		// A network in front of the server may hold a response's headers
		// until its first bytes, so a silent stream emits its first empty
		// batch at once.
		idle = time.NewTimer(0)
		defer idle.Stop()
	}
	finishedBeforeRead, err := r.finished(ctx)
	if err != nil {
		return err
	}
	cursor, err := r.start(ctx, query)
	if err != nil {
		return err
	}
	send := func(batch []E) error {
		if err := emit(batch); err != nil {
			return err
		}
		if idle != nil {
			idle.Reset(query.Heartbeat)
		}
		return nil
	}
	settleBy := time.Now().Add(settle)
	for {
		var unsettled bool
		if cursor, unsettled, err = r.drain(ctx, cursor, send); err != nil {
			return err
		}
		if !query.Follow {
			if !unsettled || time.Now().After(settleBy) {
				return nil
			}
			if !hostproto.Sleep(ctx, rereadUnsettledAfter) {
				return nil
			}
			continue
		}
		if finishedBeforeRead && !unsettled {
			return nil
		}
		var retry <-chan time.Time
		if unsettled {
			retry = time.After(rereadUnsettledAfter)
		}
		select {
		case <-wake:
		case <-finishing:
		case <-poll:
		case <-retry:
		case <-idle.C:
			if err := send(nil); err != nil {
				return err
			}
		case <-ctx.Done():
			return nil
		}
		if finishedBeforeRead, err = r.finished(ctx); err != nil {
			return err
		}
	}
}

func (r lineReader[E]) drain(ctx context.Context, cursor logPosition, send func([]E) error) (logPosition, bool, error) {
	for {
		lines, err := r.after(ctx, cursor)
		if err != nil {
			return cursor, false, fmt.Errorf("read logs: %w", err)
		}
		unsettled := false
		batch := make([]E, 0, len(lines))
		for _, l := range lines {
			if !l.settled {
				unsettled = true
				break
			}
			batch = append(batch, l.entry)
			cursor = l.at
		}
		if len(batch) > 0 {
			if err := send(batch); err != nil {
				return cursor, unsettled, err
			}
		}
		if unsettled || len(lines) < LogPage {
			return cursor, unsettled, nil
		}
	}
}

func (r lineReader[E]) start(ctx context.Context, query LogQuery) (logPosition, error) {
	cursor := logPosition{id: query.After}
	if query.After > 0 {
		writer, err := r.writerOf(ctx, query.After)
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
	tail, err := r.tail(ctx, arith.ClampInt32(min(query.Tail, database.MaxPage)))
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

func (e *Execution) logTail(ctx context.Context, source LogSource, n int32) (logPosition, error) {
	switch source.Kind {
	case LogsOfTask:
		row, err := e.queries.TaskLogTail(ctx, TaskLogTailParams{Key: source.ID, Tail: n})
		return logPosition{writer: row.Writer, id: row.ID}, err
	case LogsOfWorkload:
		row, err := e.queries.WorkloadLogTail(ctx, WorkloadLogTailParams{Key: source.ID, Tail: n})
		return logPosition{writer: row.Writer, id: row.ID}, err
	case LogsOfContainer:
		row, err := e.queries.ContainerLogTail(ctx, ContainerLogTailParams{Key: source.ID, Tail: n})
		return logPosition{writer: row.Writer, id: row.ID}, err
	}
	return logPosition{}, fmt.Errorf("unknown log source %q", source.Kind)
}

func (e *Execution) logLines(ctx context.Context, source LogSource, cursor logPosition) ([]storedLine[LogEntry], error) {
	var rows []TaskLogsAfterRow
	var err error
	switch source.Kind {
	case LogsOfTask:
		rows, err = e.queries.TaskLogsAfter(ctx, TaskLogsAfterParams{
			Key: source.ID, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: LogPage,
		})
	case LogsOfWorkload:
		var r []WorkloadLogsAfterRow
		r, err = e.queries.WorkloadLogsAfter(ctx, WorkloadLogsAfterParams{
			Key: source.ID, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: LogPage,
		})
		for _, row := range r {
			rows = append(rows, TaskLogsAfterRow(row))
		}
	case LogsOfContainer:
		var r []ContainerLogsAfterRow
		r, err = e.queries.ContainerLogsAfter(ctx, ContainerLogsAfterParams{
			Key: source.ID, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: LogPage,
		})
		for _, row := range r {
			rows = append(rows, TaskLogsAfterRow(row))
		}
	}
	lines := make([]storedLine[LogEntry], len(rows))
	for n, row := range rows {
		lines[n] = storedLine[LogEntry]{
			entry: LogEntry{
				ID: row.ID, Task: TaskID(row.TaskID), Container: ContainerID(row.ContainerID), Attempt: int(row.Attempt), Stream: LogStream(row.Stream),
				Data: row.Data, Time: row.LoggedAt,
			},
			at: logPosition{writer: row.Writer, id: row.ID}, settled: row.Settled,
		}
	}
	return lines, err
}

// CheckLogSource returns ErrNotFound unless the source belongs to the
// workspace.
func (e *Execution) CheckLogSource(ctx context.Context, workspace identity.WorkspaceID, source LogSource) error {
	_, err := e.logSourceFinished(ctx, workspace, source)
	return err
}

func (e *Execution) logSourceFinished(ctx context.Context, workspace identity.WorkspaceID, source LogSource) (bool, error) {
	var finished bool
	var err error
	switch source.Kind {
	case LogsOfTask:
		var status string
		status, err = e.queries.TaskStatus(ctx, TaskStatusParams{ID: source.ID, WorkspaceID: uuid.UUID(workspace)})
		finished = TaskStatus(status).Terminal()
	case LogsOfWorkload:
		_, err = e.queries.WorkloadInWorkspace(ctx, WorkloadInWorkspaceParams{ID: source.ID, WorkspaceID: uuid.UUID(workspace)})
	case LogsOfContainer:
		var state string
		state, err = e.queries.ContainerStateInWorkspace(ctx, ContainerStateInWorkspaceParams{ID: source.ID, WorkspaceID: uuid.UUID(workspace)})
		finished = ContainerState(state) == ContainerStopped
	default:
		return false, fmt.Errorf("unknown log source %q", source.Kind)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, apitypes.Missing(ErrNotFound, "%s %s", source.Kind, source.ID)
	}
	if err != nil {
		return false, fmt.Errorf("read log source: %w", err)
	}
	return finished, nil
}

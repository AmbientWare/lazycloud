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
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// ChannelContainerLog wakes followers of a release's container output; the
// payload is the release id.
const ChannelContainerLog database.Channel = "lc_container_log"

// ContainerLogEntry is a stored line a container printed.
type ContainerLogEntry struct {
	ID        int64
	Container ContainerID
	Stream    LogStream
	Data      string
	Time      time.Time
}

// ContainerLogLine is a line a container wrote outside attempts, for the
// HTTP request it served when Request is set.
type ContainerLogLine struct {
	LogLine
	Request *uuid.UUID
}

// AppendContainerLogs stores output a container wrote outside attempts, in
// order. Lines of a container not assigned to host are dropped. Followers of
// the release, of the workload and of the container wake on commit.
func (e *Execution) AppendContainerLogs(ctx context.Context, host compute.HostID, container ContainerID, lines []ContainerLogLine) error {
	if len(lines) == 0 {
		return nil
	}
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		return e.appendContainerLogs(ctx, tx, host, container, lines)
	})
	if err != nil {
		return fmt.Errorf("append container logs: %w", err)
	}
	return nil
}

func (e *Execution) appendContainerLogs(ctx context.Context, tx pgx.Tx, host compute.HostID, container ContainerID, lines []ContainerLogLine) error {
	params := InsertContainerLogsParams{
		ContainerID: uuid.UUID(container),
		HostID:      host.Ref(),
		Streams:     make([]string, len(lines)),
		Data:        make([]string, len(lines)),
		LoggedAt:    make([]time.Time, len(lines)),
		Requests:    make([]uuid.UUID, len(lines)),
	}
	for n, line := range lines {
		params.Streams[n] = string(line.Stream)
		// PostgreSQL text cannot hold NUL.
		params.Data[n] = strings.ReplaceAll(line.Data, "\x00", "�")
		params.LoggedAt[n] = line.Time
		if line.Request != nil {
			params.Requests[n] = *line.Request
		}
	}
	written, err := e.queries.WithTx(tx).InsertContainerLogs(ctx, params)
	if err != nil {
		return fmt.Errorf("insert container logs: %w", err)
	}
	for _, w := range written {
		if err := database.Notify(ctx, tx, ChannelContainerLog, w.ReleaseID.String()); err != nil {
			return err
		}
		if err := database.NotifyAll(ctx, tx, database.ChannelLogs, []string{container.String(), w.WorkloadID.String()}); err != nil {
			return err
		}
	}
	return nil
}

var ErrRequestNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "request not found"}

// RequestLogs returns what was written while serving an HTTP request of the
// workspace, after the cursor, in order.
func (e *Execution) RequestLogs(ctx context.Context, workspace uuid.UUID, request uuid.UUID, after int64, limit int) ([]ContainerLogEntry, error) {
	rows, err := e.queries.RequestLogsAfter(ctx, RequestLogsAfterParams{
		RequestID: &request, WorkspaceID: workspace, After: after, MaxEntries: arith.ClampInt32(min(limit, 1000)),
	})
	if err != nil {
		return nil, fmt.Errorf("read request logs: %w", err)
	}
	if len(rows) == 0 {
		known, err := e.queries.RequestExists(ctx, RequestExistsParams{RequestID: request, WorkspaceID: workspace})
		if err != nil {
			return nil, fmt.Errorf("look up request: %w", err)
		}
		if !known {
			return nil, ErrRequestNotFound
		}
	}
	return containerLogEntries(rows), nil
}

func containerLogEntries(rows []ContainerLog) []ContainerLogEntry {
	out := make([]ContainerLogEntry, len(rows))
	for n, row := range rows {
		out[n] = ContainerLogEntry{ID: row.ID, Container: ContainerID(row.ContainerID), Stream: LogStream(row.Stream), Data: row.Data, Time: row.LoggedAt}
	}
	return out
}

type ReleaseContainer struct {
	ID         ContainerID
	State      ContainerState
	ChangesDue bool
}

func (e *Execution) NewestContainer(ctx context.Context, release uuid.UUID) (ReleaseContainer, bool, error) {
	row, err := e.queries.ReleaseContainer(ctx, release)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReleaseContainer{}, false, nil
	}
	if err != nil {
		return ReleaseContainer{}, false, fmt.Errorf("read release container: %w", err)
	}
	return ReleaseContainer{ID: ContainerID(row.ID), State: ContainerState(row.State), ChangesDue: row.ChangesDue}, true, nil
}

// ReleaseLogTail returns the cursor that StreamReleaseLogs reads the last
// tail lines of the release's containers from.
func (e *Execution) ReleaseLogTail(ctx context.Context, release uuid.UUID, tail int) (int64, error) {
	first, err := e.queries.ReleaseLogTail(ctx, ReleaseLogTailParams{ReleaseID: release, Tail: arith.ClampInt32(min(tail, database.MaxPage))})
	if err != nil {
		return 0, fmt.Errorf("read release log tail: %w", err)
	}
	return max(first-1, 0), nil
}

// StreamReleaseLogs passes the output of the release's containers after the
// cursor to emit in batches. With follow it waits for more until done
// reports true or ctx ends, and emits an empty batch whenever heartbeat
// passes without one. The listener must listen on ChannelContainerLog.
func (e *Execution) StreamReleaseLogs(ctx context.Context, listener *database.Listener, release uuid.UUID, after int64, follow bool, heartbeat time.Duration, done func(context.Context) (bool, error), emit func([]ContainerLogEntry) error) error {
	return IDOrderedLines[ContainerLogEntry]{
		Channel: ChannelContainerLog, Key: release, Finished: done, ID: containerLogID,
		After: func(ctx context.Context, after int64) ([]ContainerLogEntry, error) {
			rows, err := e.queries.ReleaseLogsAfter(ctx, ReleaseLogsAfterParams{ReleaseID: release, After: after, MaxEntries: LogPage})
			return containerLogEntries(rows), err
		},
	}.Stream(ctx, listener, LogQuery{After: after, Follow: follow, Heartbeat: heartbeat}, emit)
}

func (e *Execution) StreamPreviewOutput(ctx context.Context, listener *database.Listener, workload, release uuid.UUID, query LogQuery, finished func(context.Context) (bool, error), emit func([]ContainerLogEntry) error) error {
	return streamLines(ctx, listener, e.LogSettle, query, lineReader[ContainerLogEntry]{
		channel: database.ChannelLogs, key: workload, finished: finished, pollFinished: time.Second,
		writerOf: func(ctx context.Context, id int64) (int64, error) {
			return e.queries.PreviewOutputCursor(ctx, PreviewOutputCursorParams{ID: id, ReleaseID: release})
		},
		after: func(ctx context.Context, cursor logPosition) ([]storedLine[ContainerLogEntry], error) {
			rows, err := e.queries.PreviewOutputAfter(ctx, PreviewOutputAfterParams{
				ReleaseID: release, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: LogPage,
			})
			return outputLines(rows, PreviewOutputAfterRow.line), err
		},
	}, emit)
}

// StreamContainerOutput passes what a container printed, during attempts too,
// from where query starts to emit in batches. With follow it waits for more
// until the container has stopped and its output is drained, or ctx ends, and
// emits an empty batch whenever the heartbeat passes without one.
func (e *Execution) StreamContainerOutput(ctx context.Context, listener *database.Listener, caller Caller, workspace identity.WorkspaceID, container ContainerID, query LogQuery, emit func([]ContainerLogEntry) error) error {
	if _, err := e.RouteFor(ctx, caller, workspace, container); err != nil {
		return err
	}
	id := uuid.UUID(container)
	return streamLines(ctx, listener, 0, query, lineReader[ContainerLogEntry]{
		channel: database.ChannelLogs, key: id, pollFinished: time.Second,
		finished: func(ctx context.Context) (bool, error) {
			route, err := e.Route(ctx, container)
			return route.State == ContainerStopped, err
		},
		writerOf: e.queries.OutputCursor,
		tail: func(ctx context.Context, n int32) (logPosition, error) {
			row, err := e.queries.ContainerOutputTail(ctx, ContainerOutputTailParams{ContainerID: id, Tail: n})
			return logPosition{writer: row.Writer, id: row.ID}, err
		},
		after: func(ctx context.Context, cursor logPosition) ([]storedLine[ContainerLogEntry], error) {
			rows, err := e.queries.ContainerOutputAfter(ctx, ContainerOutputAfterParams{
				ContainerID: id, AfterWriter: cursor.writer, AfterID: cursor.id, MaxEntries: LogPage,
			})
			return outputLines(rows, ContainerOutputAfterRow.line), err
		},
	}, emit)
}

func containerLogID(entry ContainerLogEntry) int64 { return entry.ID }

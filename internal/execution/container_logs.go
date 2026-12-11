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
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// ChannelContainerLog wakes followers of a release's container output; the
// payload is the release id.
const ChannelContainerLog database.Channel = "lc_container_log"

// ContainerLogEntry is a stored line of a container's own output.
type ContainerLogEntry struct {
	ID     int64
	Stream LogStream
	Data   string
	Time   time.Time
}

// ContainerLogLine is a line a container wrote outside attempts, for the
// HTTP request it served when Request is set.
type ContainerLogLine struct {
	LogLine
	Request *uuid.UUID
}

// AppendContainerLogs stores output a container wrote outside attempts, in
// order. Lines of a container not assigned to host are dropped. Followers of
// the release and of the workload wake on commit.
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
		if err := database.Notify(ctx, tx, database.ChannelLogs, w.WorkloadID.String()); err != nil {
			return err
		}
	}
	return nil
}

// RequestLogs returns what was written while serving an HTTP request of the
// workspace, after the cursor, in order.
func (e *Execution) RequestLogs(ctx context.Context, workspace uuid.UUID, request uuid.UUID, after int64, limit int) ([]ContainerLogEntry, error) {
	rows, err := e.queries.RequestLogsAfter(ctx, RequestLogsAfterParams{
		RequestID: &request, WorkspaceID: workspace, After: after, MaxEntries: arith.ClampInt32(min(limit, 1000)),
	})
	if err != nil {
		return nil, fmt.Errorf("read request logs: %w", err)
	}
	return containerLogEntries(rows), nil
}

// RequestWrote reports whether anything was written while serving the
// request in the workspace.
func (e *Execution) RequestWrote(ctx context.Context, workspace uuid.UUID, request uuid.UUID) (bool, error) {
	wrote, err := e.queries.RequestHasLogs(ctx, RequestHasLogsParams{RequestID: &request, WorkspaceID: workspace})
	if err != nil {
		return false, fmt.Errorf("read request logs: %w", err)
	}
	return wrote, nil
}

func containerLogEntries(rows []ContainerLog) []ContainerLogEntry {
	out := make([]ContainerLogEntry, len(rows))
	for n, row := range rows {
		out[n] = ContainerLogEntry{ID: row.ID, Stream: LogStream(row.Stream), Data: row.Data, Time: row.LoggedAt}
	}
	return out
}

// ReleaseContainer is the newest live container of a release.
type ReleaseContainer struct {
	ID    ContainerID
	State ContainerState
	Host  *uuid.UUID
}

// NewestContainer returns the release's newest live container, or false.
func (e *Execution) NewestContainer(ctx context.Context, release uuid.UUID) (ReleaseContainer, bool, error) {
	row, err := e.queries.ReleaseContainer(ctx, release)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReleaseContainer{}, false, nil
	}
	if err != nil {
		return ReleaseContainer{}, false, fmt.Errorf("read release container: %w", err)
	}
	return ReleaseContainer{ID: ContainerID(row.ID), State: ContainerState(row.State), Host: row.HostID}, true, nil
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
	return streamContainerLogs(ctx, listener, release, after, follow, heartbeat, nil, done,
		func(after int64) ([]ContainerLogEntry, error) {
			rows, err := e.queries.ReleaseLogsAfter(ctx, ReleaseLogsAfterParams{ReleaseID: release, After: after, MaxEntries: logBatch})
			if err != nil {
				return nil, fmt.Errorf("read container logs: %w", err)
			}
			return containerLogEntries(rows), nil
		}, emit)
}

// StreamContainerOutput passes what a container wrote outside attempts from
// where query starts to emit in batches. With follow it waits for more until
// the container has stopped and its output is drained, or ctx ends, and
// emits an empty batch whenever the heartbeat passes without one.
func (e *Execution) StreamContainerOutput(ctx context.Context, listener *database.Listener, caller Caller, workspace identity.WorkspaceID, container ContainerID, query LogQuery, emit func([]ContainerLogEntry) error) error {
	if _, err := e.RouteFor(ctx, caller, workspace, container); err != nil {
		return err
	}
	after := query.After
	if query.Tail > 0 {
		first, err := e.queries.ContainerOutputTail(ctx, ContainerOutputTailParams{
			ContainerID: uuid.UUID(container), Tail: arith.ClampInt32(min(query.Tail, database.MaxPage)),
		})
		if err != nil {
			return fmt.Errorf("read container output tail: %w", err)
		}
		after = max(after, first-1)
	}
	release, err := e.queries.ContainerReleaseOf(ctx, uuid.UUID(container))
	if err != nil {
		return fmt.Errorf("read container release: %w", err)
	}
	done := func(ctx context.Context) (bool, error) {
		r, err := e.Route(ctx, container)
		if err != nil {
			return false, err
		}
		return r.State == ContainerStopped, nil
	}
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	return streamContainerLogs(ctx, listener, release, after, query.Follow, query.Heartbeat, poll.C, done,
		func(after int64) ([]ContainerLogEntry, error) {
			rows, err := e.queries.ContainerOutputAfter(ctx, ContainerOutputAfterParams{ContainerID: uuid.UUID(container), After: after, MaxEntries: logBatch})
			if err != nil {
				return nil, fmt.Errorf("read container output: %w", err)
			}
			return containerLogEntries(rows), nil
		}, emit)
}

func streamContainerLogs(ctx context.Context, listener *database.Listener, release uuid.UUID, after int64, follow bool, heartbeat time.Duration,
	poll <-chan time.Time, done func(context.Context) (bool, error), read func(after int64) ([]ContainerLogEntry, error), emit func([]ContainerLogEntry) error,
) error {
	var wake <-chan struct{}
	var idle *time.Timer
	if follow {
		var cancel func()
		wake, cancel = listener.Subscribe(ChannelContainerLog, release.String())
		defer cancel()
		idle = time.NewTimer(heartbeat)
		defer idle.Stop()
	}
	for {
		finishedBeforeRead := !follow
		if follow {
			var err error
			if finishedBeforeRead, err = done(ctx); err != nil {
				return err
			}
		}
		for {
			batch, err := read(after)
			if err != nil {
				return err
			}
			if len(batch) > 0 {
				if err := emit(batch); err != nil {
					return err
				}
				if idle != nil {
					idle.Reset(heartbeat)
				}
				after = batch[len(batch)-1].ID
			}
			if len(batch) < logBatch {
				break
			}
		}
		if finishedBeforeRead {
			return nil
		}
		select {
		case <-wake:
		case <-poll:
		case <-idle.C:
			if err := emit(nil); err != nil {
				return err
			}
			idle.Reset(heartbeat)
		case <-ctx.Done():
			return nil
		}
	}
}

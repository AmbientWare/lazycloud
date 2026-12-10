package databases

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const logSourceCheck = 15 * time.Second

type LogQuery struct {
	After     int64
	Tail      int
	Follow    bool
	Heartbeat time.Duration
}

type LogSource struct {
	workspace identity.WorkspaceID
	id        ID
	release   uuid.UUID
}

func (d *Databases) LogSource(ctx context.Context, workspace identity.WorkspaceID, id ID) (LogSource, error) {
	release, err := d.queries.DatabaseRelease(ctx, DatabaseReleaseParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
	if errors.Is(err, pgx.ErrNoRows) {
		return LogSource{}, ErrNotFound
	}
	if err != nil {
		return LogSource{}, fmt.Errorf("read database release: %w", err)
	}
	return LogSource{workspace: workspace, id: id, release: release}, nil
}

// StreamLogs reads the containers of the release the database ran when
// source was taken, from the later of after and the start of the last tail
// lines. A followed stream ends within logSourceCheck of the database
// changing size or being deleted. The listener must listen on
// execution.ChannelContainerLog.
func (d *Databases) StreamLogs(ctx context.Context, listener *database.Listener, source LogSource, query LogQuery, emit func([]execution.ContainerLogEntry) error) error {
	after := query.After
	if query.Tail > 0 {
		tail, err := d.execution.ReleaseLogTail(ctx, source.release, query.Tail)
		if err != nil {
			return err
		}
		after = max(after, tail)
	}
	var checked time.Time
	done := func(ctx context.Context) (bool, error) {
		if time.Since(checked) < logSourceCheck {
			return false, nil
		}
		now, err := d.LogSource(ctx, source.workspace, source.id)
		checked = time.Now()
		if errors.Is(err, ErrNotFound) {
			return true, nil
		}
		return now.release != source.release, err
	}
	streams := postgresStreams{}
	return d.execution.StreamReleaseLogs(ctx, listener, source.release, after, query.Follow, query.Heartbeat, done,
		func(entries []execution.ContainerLogEntry) error {
			for i := range entries {
				entries[i].Stream = streams.of(entries[i])
			}
			return emit(entries)
		})
}

// Postgres writes every line of its log to stderr, so a line in its format
// is an error only at a level that says so, and a DETAIL, HINT, CONTEXT or
// STATEMENT line belongs to the line its backend logged before it.
var postgresLogLine = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \S+ \S+ \[(\d+)\] ([A-Z0-9]+): `)

type postgresStreams map[string]execution.LogStream

func (last postgresStreams) of(e execution.ContainerLogEntry) execution.LogStream {
	if e.Stream != execution.LogStderr {
		return e.Stream
	}
	line := postgresLogLine.FindStringSubmatch(e.Data)
	if line == nil {
		return e.Stream
	}
	backend, level := line[1], line[2]
	switch level {
	case "ERROR", "FATAL", "PANIC":
		last[backend] = execution.LogStderr
	case "DETAIL", "HINT", "CONTEXT", "STATEMENT", "QUERY", "LOCATION":
		if _, logged := last[backend]; !logged {
			last[backend] = execution.LogStdout
		}
	default:
		last[backend] = execution.LogStdout
	}
	return last[backend]
}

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

type LogSource struct {
	workspace identity.WorkspaceID
	id        ID
	workload  uuid.UUID
}

func (d *Databases) LogSource(ctx context.Context, workspace identity.WorkspaceID, id ID) (LogSource, error) {
	workload, err := d.queries.DatabasePrimaryWorkload(ctx, DatabasePrimaryWorkloadParams{WorkspaceID: uuid.UUID(workspace), ID: uuid.UUID(id)})
	if errors.Is(err, pgx.ErrNoRows) {
		return LogSource{}, ErrNotFound
	}
	if err != nil {
		return LogSource{}, fmt.Errorf("read the database's primary: %w", err)
	}
	return LogSource{workspace: workspace, id: id, workload: workload}, nil
}

// StreamLogs reads the containers of the node that was primary when source
// was taken. A followed stream ends within logSourceCheck of the database
// getting another primary or being deleted. The listener must listen on
// database.ChannelLogs.
func (d *Databases) StreamLogs(ctx context.Context, listener *database.Listener, source LogSource, query execution.LogQuery, emit func([]execution.ContainerLogEntry) error) error {
	var checked time.Time
	var gone bool
	done := func(ctx context.Context) (bool, error) {
		if gone || time.Since(checked) < logSourceCheck {
			return gone, nil
		}
		now, err := d.LogSource(ctx, source.workspace, source.id)
		checked = time.Now()
		if err != nil && !errors.Is(err, ErrNotFound) {
			return false, err
		}
		gone = now.workload != source.workload
		return gone, nil
	}
	streams := postgresStreams{}
	return d.execution.StreamWorkloadOutputUntil(ctx, listener, source.workload, query, done,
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

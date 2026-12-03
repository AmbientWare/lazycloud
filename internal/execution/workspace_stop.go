package execution

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/identity"
)

const stopWorkspaceBatch = 100

// StopWorkspace winds down a workspace that identity marked deleting and
// returns how many of its containers are still live. It cancels running
// tasks, so draining containers go idle and their hosts stop them.
func (e *Execution) StopWorkspace(ctx context.Context, workspace identity.WorkspaceID) (int, error) {
	running, err := e.queries.RunningWorkspaceTasks(ctx, RunningWorkspaceTasksParams{
		WorkspaceID: uuid.UUID(workspace), RowLimit: stopWorkspaceBatch,
	})
	if err != nil {
		return 0, fmt.Errorf("list running tasks: %w", err)
	}
	for _, task := range running {
		if _, err := e.CancelTask(ctx, workspace, TaskID(task)); err != nil {
			return 0, err
		}
	}
	live, err := e.queries.LiveWorkspaceContainers(ctx, uuid.UUID(workspace))
	if err != nil {
		return 0, fmt.Errorf("count live containers: %w", err)
	}
	return int(live), nil
}

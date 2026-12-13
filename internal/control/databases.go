package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const DatabaseApp = "db"

var errAppOfOtherKind = errors.New("the name belongs to an app of the other kind")

func reserved(app string) error {
	return &apitypes.Error{Code: apitypes.Conflict, Message: app + " is reserved for databases"}
}

// SetDatabaseWorkload moves a database's workload to state. Making it active
// is the one way a database that stopped starting after failed starts
// starts again; it is refused while execution holds the release on a start
// that failed moments ago.
func SetDatabaseWorkload(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, id WorkloadID, state WorkloadState) error {
	err := changeWorkloadIn(ctx, tx, New(tx), execution.CallerDatabases, workspace, id,
		func(ctx context.Context, tx pgx.Tx, q *Queries, row LockWorkloadRow) error {
			if state == WorkloadActive && row.ActiveReleaseID != nil {
				held, err := execution.RetryStarts(ctx, tx, []uuid.UUID{*row.ActiveReleaseID})
				if err != nil {
					return err
				}
				if failure := held[*row.ActiveReleaseID]; failure != nil {
					return &apitypes.Error{Code: apitypes.Conflict, Message: "the database's last start failed moments ago: " + failure.Message + "; start it again shortly"}
				}
			}
			return applyWorkloadState(ctx, q, row, state)
		})
	if err != nil {
		return fmt.Errorf("set database workload %s %s: %w", uuid.UUID(id), state, err)
	}
	return nil
}

type DatabaseRelease struct {
	Workload WorkloadID
	Release  apitypes.Release
}

func DeployDatabase(ctx context.Context, tx pgx.Tx, workspace identity.WorkspaceID, spec apitypes.WorkloadSpec) (DatabaseRelease, error) {
	if spec.Pod == nil || spec.Pod.Kind != apitypes.PodKindDatabase || spec.Pod.Command == nil {
		return DatabaseRelease{}, fmt.Errorf("deploy database %s: the spec is not a database pod with a command", spec.Name)
	}
	script := sha256.Sum256([]byte(strings.Join(*spec.Pod.Command, "\x00")))
	spec.Source = apitypes.SourceRef{Sha256: hex.EncodeToString(script[:])}
	f, err := resolveFunction(spec)
	if err != nil {
		return DatabaseRelease{}, err
	}
	q := New(tx)
	app, err := ensureApp(ctx, tx, q, workspace, DatabaseApp, true, false, []resolvedFunction{f})
	if errors.Is(err, errAppOfOtherKind) {
		return DatabaseRelease{}, &apitypes.Error{
			Code:    apitypes.Conflict,
			Message: "this workspace has an app named " + DatabaseApp + ", the name its databases use; delete that app or deploy it under another name first",
		}
	}
	if err != nil {
		return DatabaseRelease{}, err
	}
	release, workload, err := deployFunction(ctx, tx, q, uuid.UUID(workspace), app, f, false)
	if err != nil {
		return DatabaseRelease{}, err
	}
	if err := execution.PodsChanged(ctx, tx, workspace); err != nil {
		return DatabaseRelease{}, err
	}
	return DatabaseRelease{Workload: WorkloadID(workload), Release: release}, nil
}

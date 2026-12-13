package control

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// PrepareRelease returns a release of the workload spec names that runs
// spec, for calls from a working tree. A release of the workload with the
// same resolved spec is reused, the active one first, so unchanged code
// reaches the deployed containers; a stopped workload reuses only
// working-tree releases. Otherwise an unversioned release is inserted; it is
// never active and its tasks name it explicitly. A missing app or workload is
// created without being deployed. A spec a deploy would refuse is refused
// the same way.
func (c *Control) PrepareRelease(ctx context.Context, workspace identity.WorkspaceID, app string, spec apitypes.WorkloadSpec) (apitypes.Release, error) {
	function := spec.Name
	f, err := resolveFunction(spec)
	if err != nil {
		return apitypes.Release{}, err
	}
	var out apitypes.Release
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := compute.CheckMachineRuns(ctx, tx, uuid.UUID(workspace), spec); err != nil {
			return err
		}
		q := c.queries.WithTx(tx)
		appRow, err := admit(ctx, tx, q, workspace, app, false, []resolvedFunction{f})
		if err != nil {
			return err
		}
		workload, err := q.UpsertWorkload(ctx, UpsertWorkloadParams{
			AppID: appRow.ID, Kind: string(f.spec.Kind), Name: function, State: string(WorkloadActive),
		})
		if err != nil {
			return fmt.Errorf("ensure workload: %w", err)
		}
		existing, err := q.ReleaseByDigest(ctx, ReleaseByDigestParams{
			WorkloadID: workload.ID, SpecDigest: f.digest, ActiveReleaseID: workload.ActiveReleaseID,
			UnversionedOnly: held(WorkloadState(workload.DesiredState), AppState(appRow.State)),
		})
		if err == nil {
			out = apitypes.Release{
				Id: existing.ID, Name: function, Version: database.IntOf(existing.Version), CreatedAt: existing.CreatedAt, Spec: f.spec,
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("find release: %w", err)
		}
		inserted, err := addRelease(ctx, q, workload.ID, f, nil)
		if err != nil {
			return err
		}
		out = apitypes.Release{Id: inserted.ID, Name: function, CreatedAt: inserted.CreatedAt, Spec: f.spec}
		return nil
	})
	if err != nil {
		return apitypes.Release{}, fmt.Errorf("prepare %s.%s: %w", app, function, err)
	}
	return out, nil
}

func held(workload WorkloadState, app AppState) bool {
	return workload != WorkloadActive || app != AppActive
}

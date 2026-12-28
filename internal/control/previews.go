package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// PreviewLease is how long a preview lives without a renewal. Following its
// output renews it, so a closed terminal stops it within this long.
const PreviewLease = time.Minute

type Preview struct {
	Release   uuid.UUID
	Workload  uuid.UUID
	App, Name string
	Kind      apitypes.PreviewKind
	Spec      apitypes.WorkloadSpec
	// Live is false once the preview was stopped, its lease lapsed or its
	// timeout passed.
	Live           bool
	LeaseExpiresAt time.Time
	DeadlineAt     *time.Time
	CreatedAt      time.Time
}

func PreviewKind(spec apitypes.WorkloadSpec) apitypes.PreviewKind {
	if spec.Http == nil {
		return apitypes.PreviewKindFunction
	}
	return apitypes.PreviewKind(spec.Http.Kind)
}

// CreatePreview records a preview release of spec in app and its lease in
// one transaction. A workload never deployed is created stopped, so its
// preview serves without deploying it.
func (c *Control) CreatePreview(ctx context.Context, workspace identity.WorkspaceID, user identity.UserID, app string, spec apitypes.WorkloadSpec, timeoutSeconds int) (Preview, error) {
	if spec.Pod != nil {
		return Preview{}, invalidSpec(spec, "pods, devboxes and sandboxes are not served; deploy or create them")
	}
	f, err := resolveFunction(spec)
	if err != nil {
		return Preview{}, err
	}
	resolved := f.spec
	out := Preview{App: app, Name: spec.Name, Kind: PreviewKind(resolved), Spec: resolved, Live: true}
	err = pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		appRow, err := admit(ctx, tx, q, workspace, app, false, []resolvedFunction{f})
		if err != nil {
			return err
		}
		workload, err := q.UpsertWorkload(ctx, UpsertWorkloadParams{
			AppID: appRow.ID, Kind: string(resolved.Kind), Name: spec.Name, State: string(WorkloadStopped),
		})
		if err != nil {
			return fmt.Errorf("ensure workload: %w", err)
		}
		release, err := addRelease(ctx, q, workload.ID, f, nil)
		if err != nil {
			return err
		}
		lease, err := q.InsertPreview(ctx, InsertPreviewParams{
			ReleaseID: release.ID, WorkspaceID: uuid.UUID(workspace), UserID: uuid.UUID(user), Kind: string(out.Kind),
			LeaseSeconds: PreviewLease.Seconds(), TimeoutSeconds: int64(timeoutSeconds),
		})
		if err != nil {
			return fmt.Errorf("insert preview: %w", err)
		}
		out.Release, out.Workload, out.LeaseExpiresAt, out.DeadlineAt, out.CreatedAt = release.ID, workload.ID, lease.LeaseExpiresAt, lease.DeadlineAt, lease.CreatedAt
		return database.Notify(ctx, tx, database.ChannelExecution, release.ID.String())
	})
	if err != nil {
		return Preview{}, fmt.Errorf("create preview of %s: %w", spec.Name, err)
	}
	return out, nil
}

func (c *Control) GetPreview(ctx context.Context, workspace identity.WorkspaceID, release uuid.UUID) (Preview, error) {
	row, err := c.queries.PreviewRow(ctx, PreviewRowParams{ReleaseID: release, WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return Preview{}, apitypes.Missing(ErrNotFound, "preview %s", release)
	}
	if err != nil {
		return Preview{}, fmt.Errorf("read preview: %w", err)
	}
	out := Preview{
		Release: row.ReleaseID, Workload: row.WorkloadID, App: row.AppName, Name: row.Name, Kind: apitypes.PreviewKind(row.Kind), Live: row.Live,
		LeaseExpiresAt: row.LeaseExpiresAt, DeadlineAt: row.DeadlineAt, CreatedAt: row.CreatedAt, Spec: row.Spec,
	}
	return out, nil
}

var errPreviewStopped error = &apitypes.Error{Code: apitypes.Conflict, Message: "the preview has stopped"}

func (c *Control) ChangePreview(ctx context.Context, workspace identity.WorkspaceID, release uuid.UUID, changes storage.Digest) error {
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		stored, err := q.RegisteredSources(ctx, RegisteredSourcesParams{WorkspaceID: uuid.UUID(workspace), Digests: [][]byte{changes[:]}})
		if err != nil {
			return fmt.Errorf("read registered sources: %w", err)
		}
		if len(stored) == 0 {
			return apitypes.Invalid("source %s is not uploaded", changes)
		}
		live, err := q.ChangePreview(ctx, ChangePreviewParams{ReleaseID: release, WorkspaceID: uuid.UUID(workspace), Changes: changes[:]})
		if err != nil {
			return fmt.Errorf("record the changes: %w", err)
		}
		if live == 0 {
			return errPreviewStopped
		}
		return execution.PreviewChanged(ctx, tx, release)
	})
	if err != nil {
		return fmt.Errorf("change preview %s: %w", release, err)
	}
	return nil
}

// RenewPreview extends a live preview's lease and reports whether it is
// still live.
func (c *Control) RenewPreview(ctx context.Context, release uuid.UUID) (bool, error) {
	_, err := c.queries.RenewPreview(ctx, RenewPreviewParams{ReleaseID: release, LeaseSeconds: PreviewLease.Seconds()})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("renew preview: %w", err)
	}
	return true, nil
}

// StopPreview stops a preview; planning drains its container.
func (c *Control) StopPreview(ctx context.Context, workspace identity.WorkspaceID, release uuid.UUID) error {
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		if err := c.queries.WithTx(tx).StopPreview(ctx, StopPreviewParams{ReleaseID: release, WorkspaceID: uuid.UUID(workspace)}); err != nil {
			return fmt.Errorf("stop preview: %w", err)
		}
		return database.Notify(ctx, tx, database.ChannelExecution, release.String())
	})
	if err != nil {
		return fmt.Errorf("stop preview %s: %w", release, err)
	}
	return nil
}

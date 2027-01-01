package execution

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database"
)

// RetryStarts applies a user action, such as a resume, deploy, task or
// request, to releases in tx. Background restarts stop at the start failure
// limit; only these actions start a stopped release again. A release
// stopped by a load error or the limit gets one fresh start: its load error
// is cleared and its count set one short of the limit, so another failure
// stops it at once. A release whose newest container stopped within the
// backoff at the limit is held instead, with that start's Failure, so
// traffic retries it at most once per window. The returned map holds the
// held releases. The row lock lets one concurrent action retry; the rest
// see the fresh count and wait for that start.
func RetryStarts(ctx context.Context, tx pgx.Tx, releases []uuid.UUID) (map[uuid.UUID]*Failure, error) {
	held := map[uuid.UUID]*Failure{}
	q := New(tx)
	locked, err := q.LockGivenUpReleases(ctx, LockGivenUpReleasesParams{Ids: releases, StartFailureLimit: StartFailureLimit})
	if err != nil {
		return nil, fmt.Errorf("lock releases that gave up: %w", err)
	}
	if len(locked) == 0 {
		return held, nil
	}
	rows, err := q.GivenUpReleases(ctx, GivenUpReleasesParams{Ids: locked, StartFailureLimit: StartFailureLimit})
	if err != nil {
		return nil, fmt.Errorf("read releases that gave up: %w", err)
	}
	var retried []uuid.UUID
	for _, row := range rows {
		window := startBackoff(max(row.StartFailures, StartFailureLimit))
		if row.StoppedAt == nil || time.Since(*row.StoppedAt) >= window {
			retried = append(retried, row.ID)
			continue
		}
		held[row.ID] = row.failure()
	}
	if len(retried) == 0 {
		return held, nil
	}
	if err := q.RetryReleaseStarts(ctx, RetryReleaseStartsParams{StartFailures: StartFailureLimit - 1, Ids: retried}); err != nil {
		return nil, fmt.Errorf("retry release starts: %w", err)
	}
	if err := database.NotifyAll(ctx, tx, database.ChannelExecution, uuidStrings(retried)); err != nil {
		return nil, err
	}
	return held, nil
}

func (r GivenUpReleasesRow) failure() *Failure {
	if r.LoadError != nil {
		return &Failure{Kind: FailureLoadError, Message: *r.LoadError}
	}
	return &Failure{Kind: FailureStartFailed, Message: r.Reason}
}

func (e *Execution) GaveUp(ctx context.Context, release uuid.UUID) (*Failure, error) {
	rows, err := e.queries.GivenUpReleases(ctx, GivenUpReleasesParams{Ids: []uuid.UUID{release}, StartFailureLimit: StartFailureLimit})
	if err != nil {
		return nil, fmt.Errorf("read whether the release gave up: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0].failure(), nil
}

// RetryStart applies a user action to one release in its own transaction:
// the Failure it is held on, or nil to go ahead.
func (e *Execution) RetryStart(ctx context.Context, release uuid.UUID) (*Failure, error) {
	var held *Failure
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		retries, err := RetryStarts(ctx, tx, []uuid.UUID{release})
		held = retries[release]
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("retry start: %w", err)
	}
	return held, nil
}

// ForgetStartFailures gives a release that runs for a new reason all its
// starts.
func ForgetStartFailures(ctx context.Context, tx pgx.Tx, release uuid.UUID) error {
	if err := New(tx).ResetStartFailures(ctx, release); err != nil {
		return fmt.Errorf("reset the start failures of release %s: %w", release, err)
	}
	return nil
}

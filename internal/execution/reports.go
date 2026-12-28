package execution

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// ReportPhase is what a host observed of a container.
type ReportPhase string

const (
	// ReportPreparing: the host is fetching the image, source and runtime.
	ReportPreparing ReportPhase = "preparing"
	// ReportStarting: the container runs and its slots are loading.
	ReportStarting ReportPhase = "starting"
	// ReportReady: every slot loaded the handler.
	ReportReady ReportPhase = "ready"
	// ReportExited: the container is gone.
	ReportExited ReportPhase = "exited"
	// ReportWaitingForVolume: the host waits for storage to grant the
	// container's block volume.
	ReportWaitingForVolume ReportPhase = "waiting_for_volume"
	// ReportUnhealthy: the container's command stopped answering its probe
	// after it was ready.
	ReportUnhealthy ReportPhase = "unhealthy"
)

// ContainerReport is a host's observation of one container.
type ContainerReport struct {
	Container ContainerID
	Phase     ReportPhase
	// Exit is set for ReportExited.
	Exit *ContainerExit
	// Running lists the attempts the container's slots are running.
	Running []AttemptID
	// ObservedAt is when the host took the report. A ready report loses
	// running attempts that started before it and are missing from Running.
	ObservedAt time.Time
	Changes    *storage.Digest
}

// ReportActions are commands the host must receive because of what it
// reported: containers it runs without assignment, and attempts it runs that
// already ended.
type ReportActions struct {
	Stop   []ContainerID
	Cancel []CancelCommand
}

func (a *ReportActions) merge(b ReportActions) {
	a.Stop = append(a.Stop, b.Stop...)
	a.Cancel = append(a.Cancel, b.Cancel...)
}

// ApplyReport applies one container report from host. Ready moves a starting
// container to ready, resets its release's start failures unless it is a
// database's and wakes waiting claims. A ready report lists every attempt the container's slots run, so
// running attempts it omits that started before it are lost. Exited stops
// the container. Waiting for a volume is recorded on the container until a
// later report shows the start going on. Unhealthy drains a database's
// container, so its host stops it with its grace and releases its volume
// before planning starts another, and counts as a failed start; other
// containers have no probe that reports it. A container the host runs but
// durable state does not assign to it, or has stopped, must stop.
func (e *Execution) ApplyReport(ctx context.Context, host compute.HostID, report ContainerReport) (ReportActions, error) {
	var actions ReportActions
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		actions = ReportActions{}
		q := e.queries.WithTx(tx)
		row, err := q.LockContainer(ctx, uuid.UUID(report.Container))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("lock container: %w", err)
		}
		state := ContainerState(row.State)
		assigned := err == nil && row.HostID != nil && *row.HostID == uuid.UUID(host)
		if !assigned || state == ContainerStopped {
			if report.Phase != ReportExited {
				actions.Stop = append(actions.Stop, report.Container)
			}
			return nil
		}
		waiting := row.VolumeWaitAt != nil && row.VolumeReadyAt == nil
		switch {
		case report.Phase == ReportWaitingForVolume && !waiting:
			if err := q.RecordVolumeWait(ctx, row.ID); err != nil {
				return fmt.Errorf("record volume wait: %w", err)
			}
		case report.Phase != ReportWaitingForVolume && waiting:
			if err := q.RecordVolumeReady(ctx, row.ID); err != nil {
				return fmt.Errorf("record volume wait end: %w", err)
			}
		}
		if report.Phase != ReportExited {
			if err := recordChanges(ctx, tx, row, report); err != nil {
				return err
			}
		}
		switch report.Phase {
		case ReportPreparing, ReportStarting, ReportWaitingForVolume:
		case ReportReady:
			if state == ContainerStarting {
				if err := q.MarkContainerReady(ctx, row.ID); err != nil {
					return fmt.Errorf("mark container ready: %w", err)
				}
				if err := database.Notify(ctx, tx, database.ChannelContainerOp, report.Container.String()); err != nil {
					return err
				}
			}
			if state == ContainerStarting && !row.buildContainer() {
				release := *row.ReleaseID
				if !row.pod() {
					if err := q.ResetStartFailures(ctx, release); err != nil {
						return fmt.Errorf("reset start failures: %w", err)
					}
				}
				if err := database.Notify(ctx, tx, database.ChannelExecution, release.String()); err != nil {
					return err
				}
				if err := database.Notify(ctx, tx, database.ChannelClaim, release.String()); err != nil {
					return err
				}
			}
			if err := e.loseOmittedAttempts(ctx, tx, report); err != nil {
				return err
			}
		case ReportExited:
			exit := ContainerExit{Reason: StopCrashed}
			if report.Exit != nil {
				exit = *report.Exit
			}
			if !row.buildContainer() {
				superseded, err := q.ChangesSuperseded(ctx, ChangesSupersededParams{ReleaseID: *row.ReleaseID, Changes: digestBytes(report.Changes)})
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return fmt.Errorf("read the preview's changes: %w", err)
				}
				exit.Superseded = superseded
			}
			return e.containerExited(ctx, tx, report.Container, exit)
		case ReportUnhealthy:
			return e.drainUnhealthy(ctx, tx, row)
		}
		cancel, err := endedAttempts(ctx, q, report.Container, report.Running)
		if err != nil {
			return err
		}
		actions.Cancel = cancel
		return nil
	})
	if err != nil {
		return ReportActions{}, fmt.Errorf("apply report of container %s: %w", report.Container, err)
	}
	return actions, nil
}

func (e *Execution) drainUnhealthy(ctx context.Context, tx pgx.Tx, row LockContainerRow) error {
	q := e.queries.WithTx(tx)
	host, err := q.DrainUnhealthyDatabaseContainer(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("drain unhealthy container: %w", err)
	}
	if err := clearFailuresOfStarted(ctx, q, row); err != nil {
		return err
	}
	if _, err := q.CountStartFailure(ctx, CountStartFailureParams{ID: *row.ReleaseID, StartFailureLimit: StartFailureLimit}); err != nil {
		return fmt.Errorf("count start failure: %w", err)
	}
	return e.notifyStopped(ctx, tx, host, row.ReleaseID, nil)
}

const claimInFlightGrace = 60 * time.Second

func (e *Execution) loseOmittedAttempts(ctx context.Context, tx pgx.Tx, report ContainerReport) error {
	omitted, err := e.queries.WithTx(tx).OmittedRunningAttempts(ctx, OmittedRunningAttemptsParams{
		ContainerID: uuid.UUID(report.Container), ObservedAt: report.ObservedAt, Reported: database.IDs[uuid.UUID](report.Running),
		GraceSeconds: claimInFlightGrace.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("list omitted attempts: %w", err)
	}
	outcomes := make([]AttemptOutcome, len(omitted))
	for n, attempt := range omitted {
		outcomes[n] = AttemptOutcome{
			Attempt: AttemptID(attempt), State: AttemptLost,
			Failure: &Failure{Kind: FailureLost, Message: "the machine no longer runs the attempt"},
		}
	}
	stale, err := e.finishAttempts(ctx, tx, outcomes)
	if err != nil {
		return fmt.Errorf("lose attempts: %w", err)
	}
	if slices.Contains(stale, true) {
		return fmt.Errorf("lose attempts: %w", ErrStaleAttempt)
	}
	return nil
}

func endedAttempts(ctx context.Context, q *Queries, container ContainerID, running []AttemptID) ([]CancelCommand, error) {
	if len(running) == 0 {
		return nil, nil
	}
	rows, err := q.AttemptStates(ctx, database.IDs[uuid.UUID](running))
	if err != nil {
		return nil, fmt.Errorf("read attempt states: %w", err)
	}
	durable := map[uuid.UUID]AttemptStatesRow{}
	for _, row := range rows {
		durable[row.ID] = row
	}
	var cancel []CancelCommand
	for _, id := range running {
		row, ok := durable[uuid.UUID(id)]
		if ok && row.ContainerID == uuid.UUID(container) && AttemptState(row.State) == AttemptRunning {
			continue
		}
		cancel = append(cancel, CancelCommand{Container: container, Attempt: id})
	}
	return cancel, nil
}

// ReconcileHost applies the container list of a host's Hello. Reported
// containers are applied as reports, so a ready one loses the running
// attempts it omits. An adopted container reports starting until its slots
// restate their attempts, so its attempts keep running. Ready or draining containers assigned
// to the host that it did not report are gone, so they stop as crashed and
// their attempts are lost. Starting containers it did not report get their
// start command again from HostCommands.
func (e *Execution) ReconcileHost(ctx context.Context, host compute.HostID, reports []ContainerReport) (ReportActions, error) {
	var actions ReportActions
	reported := make(map[ContainerID]bool, len(reports))
	for _, report := range reports {
		a, err := e.ApplyReport(ctx, host, report)
		if err != nil {
			return ReportActions{}, err
		}
		actions.merge(a)
		reported[report.Container] = true
	}
	live, err := e.queries.LiveContainersOnHost(ctx, host.Ref())
	if err != nil {
		return ReportActions{}, fmt.Errorf("list host containers: %w", err)
	}
	for _, row := range live {
		state := ContainerState(row.State)
		if (state != ContainerReady && state != ContainerDraining) || reported[ContainerID(row.ID)] {
			continue
		}
		err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return e.containerExited(ctx, tx, ContainerID(row.ID), ContainerExit{
				Reason: StopCrashed, Message: "the machine no longer runs the container",
			})
		})
		if err != nil {
			return ReportActions{}, fmt.Errorf("stop missing container %s: %w", row.ID, err)
		}
	}
	return actions, nil
}

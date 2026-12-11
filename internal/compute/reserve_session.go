package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ReserveAttemptTimeout is how long a PrepareReserve waits for its answer
// before a fresh attempt supersedes it.
const ReserveAttemptTimeout = 2 * time.Minute

type ResumeOutcome string

const (
	ResumeMemoryRestored ResumeOutcome = "memory_restored"
	ResumeColdBoot       ResumeOutcome = "cold_boot"
)

type ReserveRequest struct {
	ID   string
	Mode ReserveMode
	GPUs int
}

func reserveRequestID(phaseAt time.Time) string {
	return strconv.FormatInt(phaseAt.UnixMicro(), 10)
}

type ReserveStep string

const (
	// ReserveIdle: the host is in no reserve phase the session acts on.
	ReserveIdle ReserveStep = "idle"
	// ReservePrepare: ask the host to prove it may stop.
	ReservePrepare ReserveStep = "prepare"
	// ReserveWait: the host prepares while an agent update is offered or
	// in flight; asking now would only be refused.
	ReserveWait ReserveStep = "wait"
	// ReserveRejoin: the host is resuming while a session from before its
	// stop is still open. No Hello comes on that session, so it ends and
	// the agent's next Hello settles the resume.
	ReserveRejoin ReserveStep = "rejoin"
)

// ReserveSync returns what host's open session does for its reserve phase,
// and for ReservePrepare what it asks. A host prepared without a mode
// stops plainly.
func (c *Compute) ReserveSync(ctx context.Context, host HostID) (ReserveStep, *ReserveRequest, error) {
	row, err := c.queries.ReserveSessionHost(ctx, uuid.UUID(host))
	if errors.Is(err, pgx.ErrNoRows) {
		return ReserveIdle, nil, nil
	}
	if err != nil {
		return "", nil, fmt.Errorf("read reserve host: %w", err)
	}
	if Phase(row.Phase) == PhaseResuming {
		return ReserveRejoin, nil, nil
	}
	if Phase(row.Phase) != PhasePreparing {
		return ReserveIdle, nil, nil
	}
	if row.Updating {
		return ReserveWait, nil, nil
	}
	mode := ReserveStop
	if row.ReserveMode != nil {
		mode = ReserveMode(*row.ReserveMode)
	}
	return ReservePrepare, &ReserveRequest{ID: reserveRequestID(row.PhaseAt), Mode: mode, GPUs: int(row.GpuCount)}, nil
}

// ReserveAnswer is a host's answer to a ReserveRequest.
type ReserveAnswer struct {
	RequestID    string
	Attempt      uuid.UUID
	BootID       string
	AgentVersion string
	GPUs         int
	// Refused is why the agent cannot stop; empty when it is ready.
	Refused string
	// Updating marks a refusal for an agent update in flight.
	Updating bool
}

type ReserveVerdict string

const (
	ReserveStopping ReserveVerdict = "stopping"
	ReserveReturned ReserveVerdict = "returned"
	// ReserveStale: the answer is for a request or boot no longer current.
	ReserveStale    ReserveVerdict = "stale"
	ReserveDeferred ReserveVerdict = "deferred"
)

// AnswerReserve applies a host's answer for the current return to the
// reserve. The host stops only on the agent release it should run (the
// target or one of its build, once the rollout reaches it), with every GPU
// it offers found through the driver and a passed preflight, and with no
// container still assigned; otherwise it returns to ready.
func (c *Compute) AnswerReserve(ctx context.Context, host HostID, answer ReserveAnswer) (ReserveVerdict, error) {
	if answer.Updating {
		return ReserveDeferred, nil
	}
	verdict := ReserveStale
	err := pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		q := c.queries.WithTx(tx)
		row, err := q.ReserveProofHost(ctx, ReserveProofHostParams{ID: uuid.UUID(host), AgentVersion: answer.AgentVersion})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownHost
		}
		if err != nil {
			return fmt.Errorf("read reserve host: %w", err)
		}
		if Phase(row.Phase) != PhasePreparing || reserveRequestID(row.PhaseAt) != answer.RequestID || row.BootID != answer.BootID {
			return nil
		}
		live, err := q.LiveHostContainers(ctx, &row.ID)
		if err != nil {
			return fmt.Errorf("count live containers: %w", err)
		}
		if reason := unproven(answer, row, live); reason != "" {
			if err := transition(PhasePreparing, PhaseReady); err != nil {
				return err
			}
			if _, err := q.SetHostPhase(ctx, SetHostPhaseParams{
				ID: row.ID, FromPhase: string(PhasePreparing), Phase: string(PhaseReady),
				Message: PhaseReady.Message() + "; not stopped: " + reason,
			}); err != nil {
				return fmt.Errorf("return host to ready: %w", err)
			}
			verdict = ReserveReturned
			return notifyMachines(ctx, tx, row.ID)
		}
		if err := transition(PhasePreparing, PhaseStopping); err != nil {
			return err
		}
		n, err := q.AcceptReserveStop(ctx, AcceptReserveStopParams{
			ID: row.ID, PhaseAt: row.PhaseAt, Message: PhaseStopping.Message(),
			SleepAttemptID: &answer.Attempt, SleepBootID: &answer.BootID,
			PreparedAgentVersion: &answer.AgentVersion, GpuProven: row.GpuCount > 0,
		})
		if err != nil {
			return fmt.Errorf("accept reserve stop: %w", err)
		}
		if n == 0 {
			return nil
		}
		verdict = ReserveStopping
		return notifyMachines(ctx, tx, row.ID)
	})
	if err != nil {
		return "", fmt.Errorf("answer reserve: %w", err)
	}
	return verdict, nil
}

func unproven(answer ReserveAnswer, row ReserveProofHostRow, live int64) string {
	var checks []PreflightCheck
	if err := json.Unmarshal(row.Preflight, &checks); err != nil {
		return "its preflight is unreadable"
	}
	switch {
	case answer.Refused != "":
		return answer.Refused
	case !row.Current:
		return fmt.Sprintf("the agent runs %s, not the target release's build", answer.AgentVersion)
	case row.GpuCount > 0 && answer.GPUs < int(row.GpuCount):
		return fmt.Sprintf("the driver found %d of %d GPUs", answer.GPUs, row.GpuCount)
	case len(failedChecks(checks)) > 0:
		return "preflight failed: " + strings.Join(failedChecks(checks), "; ")
	case live > 0:
		return fmt.Sprintf("containers are still assigned to it (%d)", live)
	}
	return ""
}

// settleSession moves host for the Hello OpenHostSession just recorded. A
// reserve asked to resume, or one that woke unasked, rejoins. A joining host
// bought for the reserve prepares to stop; any other enters service when
// enterService says so.
func (c *Compute) settleSession(ctx context.Context, q *Queries, host uuid.UUID, open SessionOpen) error {
	h, err := q.ResumeHost(ctx, host)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read resuming host: %w", err)
	}
	phase := Phase(h.Phase)
	outcome := resumeOutcome(h, open)
	requestedResume := phase == PhaseResuming
	wokeUnasked := outcome != nil && (phase == PhaseStopping || phase == PhaseStopped)
	if requestedResume || wokeUnasked {
		if err := rejoinFromReserve(ctx, q, host, phase, outcome); err != nil {
			return err
		}
		phase = PhaseJoining
	}
	boughtForReserve := h.ReserveMode != nil
	switch {
	case phase != PhaseJoining:
	case boughtForReserve:
		return movePhase(ctx, q, host, PhaseJoining, PhasePreparing)
	default:
		_, err := c.enterService(ctx, q, &host)
		return err
	}
	return nil
}

const updatingBeforeWork = "Updating its agent before it takes work"

// joinUpdateWindow is how long a joining host has to restart into an update
// before it is offered again; an idle host restarts in about half a minute.
// Two windows are what a joining host may spend on its update, well inside
// the boot timeout that ends a fleet host still joining.
func (c *Compute) joinUpdateWindow() time.Duration { return c.fleet.BootTimeout / 5 }

// enterService moves host, or every host when nil, from joining to ready
// when it takes work: its session is open, it was not bought for the
// reserve, and its agent runs the release it should. One still due its
// update after two update windows enters service on the release it has, as a
// ready host due an update serves; until then its phase says it is updating.
// Callers run it whenever an input changes: a Hello (the agent's release), a
// published release (the target) and each session tick (time). It returns
// the hosts that entered, which the caller notifies of.
func (c *Compute) enterService(ctx context.Context, q *Queries, host *uuid.UUID) ([]uuid.UUID, error) {
	joining, err := q.HostsEnteringService(ctx, HostsEnteringServiceParams{ID: host, LimitSeconds: (2 * c.joinUpdateWindow()).Seconds()})
	if err != nil {
		return nil, fmt.Errorf("read joining hosts: %w", err)
	}
	var entered []uuid.UUID
	for _, h := range joining {
		if !h.Enters {
			if err := q.SayHostUpdates(ctx, SayHostUpdatesParams{ID: h.ID, Message: updatingBeforeWork}); err != nil {
				return nil, fmt.Errorf("record that host %s updates: %w", h.ID, err)
			}
			continue
		}
		if err := movePhase(ctx, q, h.ID, PhaseJoining, PhaseReady); err != nil {
			return nil, err
		}
		entered = append(entered, h.ID)
	}
	return entered, nil
}

func rejoinFromReserve(ctx context.Context, q *Queries, host uuid.UUID, phase Phase, outcome *ResumeOutcome) error {
	if outcome != nil {
		if err := q.RecordResumeOutcome(ctx, RecordResumeOutcomeParams{ID: host, Outcome: (*string)(outcome)}); err != nil {
			return fmt.Errorf("record resume outcome: %w", err)
		}
	}
	if phase != PhaseResuming {
		if err := movePhase(ctx, q, host, phase, PhaseResuming); err != nil {
			return err
		}
	}
	if err := movePhase(ctx, q, host, PhaseResuming, PhaseJoining); err != nil {
		return err
	}
	if err := q.EndLastStop(ctx, host); err != nil {
		return fmt.Errorf("end the last stop: %w", err)
	}
	return nil
}

func movePhase(ctx context.Context, q *Queries, host uuid.UUID, from, to Phase) error {
	moved, err := changePhase(ctx, q, host, from, to)
	if err != nil {
		return err
	}
	if !moved {
		return fmt.Errorf("host %s left %s while locked", host, from)
	}
	return nil
}

func resumeOutcome(h ResumeHostRow, open SessionOpen) *ResumeOutcome {
	if h.SleepAttemptID == nil || open.SleepAttempt == nil || *h.SleepAttemptID != *open.SleepAttempt || h.SleepBootID == nil {
		return nil
	}
	switch {
	case open.BootID != *h.SleepBootID:
		return new(ResumeColdBoot)
	case open.SleptSeconds > 0:
		return new(ResumeMemoryRestored)
	}
	return nil
}

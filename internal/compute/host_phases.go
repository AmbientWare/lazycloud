package compute

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

var ErrPhaseTransition = errors.New("host phase transition not allowed")

func (p Phase) CanBecome(next Phase) bool {
	if next == PhaseFailed {
		return p != PhaseDeleted
	}
	if next == PhaseDeleted {
		return p != PhaseDeleted
	}
	if next == PhaseTerminating {
		return p != PhaseRequested && p != PhaseTerminating && p != PhaseFailed && p != PhaseDeleted
	}
	switch p {
	case PhaseRequested:
		return next == PhaseProvisioning || next == PhaseJoining
	case PhaseProvisioning:
		return next == PhaseBooting || next == PhaseJoining
	case PhaseBooting:
		return next == PhaseJoining
	case PhaseJoining:
		return next == PhaseReady || next == PhasePreparing || next == PhaseDraining
	case PhaseReady:
		return next == PhaseDraining || next == PhasePreparing
	case PhaseDraining:
		return next == PhaseReady
	case PhasePreparing:
		return next == PhaseStopping || next == PhaseReady || next == PhaseDraining
	case PhaseStopping:
		return next == PhaseStopped || next == PhaseResuming
	case PhaseStopped:
		return next == PhaseResuming
	case PhaseResuming:
		return next == PhaseJoining || next == PhaseStopped
	case PhaseFailed:
		return next == PhaseRequested
	case PhaseTerminating, PhaseDeleted:
	}
	return false
}

func transition(from, to Phase) error {
	if !from.CanBecome(to) {
		return fmt.Errorf("%w: %s to %s", ErrPhaseTransition, from, to)
	}
	return nil
}

func changePhase(ctx context.Context, q *Queries, host uuid.UUID, from, to Phase) (bool, error) {
	if err := transition(from, to); err != nil {
		return false, err
	}
	n, err := q.SetHostPhase(ctx, SetHostPhaseParams{ID: host, FromPhase: string(from), Phase: string(to), Message: to.Message()})
	if err != nil {
		return false, fmt.Errorf("set host phase %s: %w", to, err)
	}
	return n == 1, nil
}

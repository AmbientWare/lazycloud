package agent

import (
	"slices"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func TestAnAttemptHoldsASlotFromItsClaimUntilItEnds(t *testing.T) {
	t.Parallel()
	const attempt = "attempt"
	now := time.Now()
	claim := func(t *testing.T, a *attempts) {
		t.Helper()
		if !a.claim(attempt, now) {
			t.Fatal("the claim was refused")
		}
	}
	holds := func(running ...string) *hostproto.SlotsReady {
		return &hostproto.SlotsReady{RunningAttempts: running, StartingSlots: new(int32(0))}
	}
	for _, row := range []struct {
		name string
		do   func(*testing.T, *attempts)
		held bool
		// ending holds the slot of an attempt no longer counted as running.
		ending bool
	}{
		{name: "claimed", do: claim, held: true},
		{name: "cancelled before its claim", do: func(t *testing.T, a *attempts) {
			a.cancel(attempt, now)
			if a.claim(attempt, now) {
				t.Fatal("an attempt cancelled before its claim was taken to run")
			}
		}},
		{name: "cancelled while it runs", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.cancel(attempt, now)
		}, ending: true},
		{name: "cancelled, and its supervisor answered", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.cancel(attempt, now)
			if a.finish(attempt) {
				t.Fatal("the outcome of a cancelled attempt was wanted")
			}
		}},
		{name: "cancelled under a supervisor that answers no cancel", do: func(t *testing.T, a *attempts) {
			a.reconcile(&hostproto.SlotsReady{}, nil, now)
			claim(t, a)
			a.cancel(attempt, now)
		}},
		{name: "cancelled, then restated by its supervisor", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.cancel(attempt, now)
			if again := a.reconcile(holds(attempt), nil, now); !slices.Equal(again, []string{attempt}) {
				t.Fatalf("a supervisor that still runs a cancelled attempt is told to cancel %v", again)
			}
		}, ending: true},
		{name: "queued for a supervisor that reconnected without it", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.reconcile(holds(), []string{attempt}, now)
		}, held: true},
		{name: "lost by a supervisor that reconnected without it", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.reconcile(holds(), nil, now)
		}},
		{name: "running under a supervisor the agent adopted", do: func(_ *testing.T, a *attempts) {
			a.reconcile(holds(attempt), nil, now)
		}, held: true},
		{name: "finished, its outcome not yet recorded", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			if !a.finish(attempt) {
				t.Fatal("the outcome of a running attempt was not wanted")
			}
			a.reconcile(holds(), nil, now)
		}, held: true},
		{name: "finished, its outcome recorded", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.finish(attempt)
			a.done(attempt)
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			a := newAttempts(1)
			a.reconcile(holds(), nil, now)
			row.do(t, a)
			running, free := a.running(), a.free()
			if row.held && (!slices.Equal(running, []string{attempt}) || free != 0) {
				t.Fatalf("the attempt holds no slot: running %v, %d free", running, free)
			}
			if row.ending && (len(running) != 0 || free != 0) {
				t.Fatalf("an attempt being cancelled: running %v, %d free", running, free)
			}
			if !row.held && !row.ending && (len(running) != 0 || free != 1) {
				t.Fatalf("the attempt still holds a slot: running %v, %d free", running, free)
			}
		})
	}
}

func TestASlotStartingARunnerIsNotFree(t *testing.T) {
	t.Parallel()
	a := newAttempts(2)
	a.reconcile(&hostproto.SlotsReady{StartingSlots: new(int32(2))}, nil, time.Now())
	if free := a.free(); free != 0 {
		t.Fatalf("%d slots free while both start a runner", free)
	}
	a.setStarting(1)
	if free := a.free(); free != 1 {
		t.Fatalf("%d slots free once one of two loaded", free)
	}
}

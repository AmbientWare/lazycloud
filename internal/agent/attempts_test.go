package agent

import (
	"slices"
	"testing"
	"time"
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
	for _, row := range []struct {
		name string
		do   func(*testing.T, *attempts)
		held bool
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
		}},
		{name: "cancelled, then restated by its supervisor", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.cancel(attempt, now)
			a.reconcile([]string{attempt}, nil, now)
		}},
		{name: "queued for a supervisor that reconnected without it", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.reconcile(nil, []string{attempt}, now)
		}, held: true},
		{name: "lost by a supervisor that reconnected without it", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			a.reconcile(nil, nil, now)
		}},
		{name: "running under a supervisor the agent adopted", do: func(_ *testing.T, a *attempts) {
			a.reconcile([]string{attempt}, nil, now)
		}, held: true},
		{name: "finished, its outcome not yet recorded", do: func(t *testing.T, a *attempts) {
			claim(t, a)
			if wanted, _ := a.finish(attempt); !wanted {
				t.Fatal("the outcome of a running attempt was not wanted")
			}
			a.reconcile(nil, nil, now)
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
			row.do(t, a)
			running, free := a.running(), a.free()
			if row.held && (!slices.Equal(running, []string{attempt}) || free != 0) {
				t.Fatalf("the attempt holds no slot: running %v, %d free", running, free)
			}
			if !row.held && (len(running) != 0 || free != 1) {
				t.Fatalf("the attempt still holds a slot: running %v, %d free", running, free)
			}
		})
	}
}

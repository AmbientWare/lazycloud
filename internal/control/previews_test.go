package control

import (
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

func TestEveryContainerOfAPreviewRunsItsNewestChanges(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	e := execution.NewExecution(pool)
	host := compute.HostID(dbtest.NewHost(t, pool, 64000, 1<<36))
	owner := dbtest.One[uuid.UUID](t, pool, "select user_id from workspace_members where workspace_id = $1 and role = 'owner'", uuid.UUID(ws))
	preview, err := c.CreatePreview(t.Context(), ws, identity.UserID(owner), "reports", function("summarize"), 0)
	if err != nil {
		t.Fatal(err)
	}
	change := func(changes storage.Digest) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), "insert into source_objects (workspace_id, sha256, size_bytes) values ($1, $2, 10) on conflict do nothing", uuid.UUID(ws), changes[:]); err != nil {
			t.Fatal(err)
		}
		if err := c.ChangePreview(t.Context(), ws, preview.Release, changes); err != nil {
			t.Fatal(err)
		}
	}
	planned := func(when string, want int) {
		t.Helper()
		plan, err := e.PlanServing(t.Context(), slog.New(slog.DiscardHandler))
		if err != nil || plan.Created != want {
			t.Fatalf("%s: planning started %d containers (%v), want %d", when, plan.Created, err, want)
		}
	}
	starts := func(when string, want storage.Digest) execution.ContainerID {
		t.Helper()
		if _, err := pool.Exec(t.Context(), "update containers set state = 'starting', host_id = $1, assigned_at = now() where state = 'pending'", uuid.UUID(host)); err != nil {
			t.Fatal(err)
		}
		commands, err := e.HostCommands(t.Context(), host)
		if err != nil || len(commands.Start) != 1 {
			t.Fatalf("%s: the host starts %d containers (%v), want 1", when, len(commands.Start), err)
		}
		if got := commands.Start[0].Changes; got == nil || *got != want {
			t.Fatalf("%s: the container starts with changes %v, want %s", when, got, want)
		}
		return commands.Start[0].Container
	}
	report := func(container execution.ContainerID, phase execution.ReportPhase, holds storage.Digest, exit *execution.ContainerExit) {
		t.Helper()
		if _, err := e.ApplyReport(t.Context(), host, execution.ContainerReport{Container: container, Phase: phase, Exit: exit, Changes: &holds}); err != nil {
			t.Fatal(err)
		}
	}
	broken := &execution.ContainerExit{Reason: execution.StopLoadError, Message: "syntax error"}
	refused := &execution.ContainerExit{Reason: execution.StopStartFailed, Message: "too many files", Final: true}
	gaveUp := func(when string, kind execution.FailureKind, message string) {
		t.Helper()
		planned(when, 0)
		failure, err := e.GaveUp(t.Context(), preview.Release)
		if err != nil || failure == nil || failure.Kind != kind || failure.Message != message {
			t.Fatalf("%s: the preview gave up on %+v (%v), want %s: %s", when, failure, err, kind, message)
		}
	}
	due := func(when string, want ...storage.Digest) {
		t.Helper()
		commands, err := e.HostCommands(t.Context(), host)
		if err != nil {
			t.Fatal(err)
		}
		var got []storage.Digest
		for _, change := range commands.Changes {
			got = append(got, change.Changes)
		}
		newest, found, err := e.NewestContainer(t.Context(), preview.Release)
		if err != nil || !found || !slices.Equal(got, want) || newest.ChangesDue != (len(want) > 0) {
			t.Fatalf("%s: the host is sent changes %v and the container lacks some: %t (%v), want %v", when, got, newest.ChangesDue, err, want)
		}
	}

	planned("at first", 1)
	change(storage.Digest{1})
	first := starts("changed before a host had it", storage.Digest{1})
	change(storage.Digest{2})
	report(first, execution.ReportExited, storage.Digest{1}, broken)
	planned("after changes since replaced failed", 1)
	second := starts("after a failure", storage.Digest{2})
	report(second, execution.ReportExited, storage.Digest{2}, broken)
	gaveUp("after the newest changes failed", execution.FailureLoadError, "syntax error")
	change(storage.Digest{2})
	planned("after the same changes were sent again", 1)
	report(starts("sent again", storage.Digest{2}), execution.ReportExited, storage.Digest{2}, refused)
	gaveUp("after the last start failed", execution.FailureStartFailed, "too many files")

	change(storage.Digest{3})
	planned("after a fix", 1)
	third := starts("after a fix", storage.Digest{3})
	report(third, execution.ReportReady, storage.Digest{3}, nil)
	if _, err := e.CreateInstance(t.Context(), ws, execution.InstanceRequest{Release: &preview.Release, Shell: true}); err != nil {
		t.Fatal(err)
	}
	due("ready with its changes, beside a shell")
	change(storage.Digest{4})
	due("changed while ready", storage.Digest{4})
	change(storage.Digest{5})
	report(third, execution.ReportReady, storage.Digest{4}, nil)
	due("holding changes since replaced", storage.Digest{5})
	report(third, execution.ReportReady, storage.Digest{5}, nil)
	due("holding the newest")
	change(storage.Digest{6})
	report(third, execution.ReportExited, storage.Digest{5}, broken)
	planned("after a load of changes since replaced failed", 1)

	if err := c.StopPreview(t.Context(), ws, preview.Release); err != nil {
		t.Fatal(err)
	}
	var conflict *apitypes.Error
	if err := c.ChangePreview(t.Context(), ws, preview.Release, storage.Digest{3}); !errors.As(err, &conflict) || conflict.Code != apitypes.Conflict {
		t.Fatalf("changing a stopped preview: %v, want a conflict", err)
	}
}

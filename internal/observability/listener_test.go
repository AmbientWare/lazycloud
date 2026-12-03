package observability_test

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestStreamsPerCallerAreCapped(t *testing.T) {
	t.Parallel()
	cfg := observability.DefaultChangesConfig()
	cfg.MaxPerPrincipal = 2
	hub, err := observability.NewChanges(nil, cfg, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ws := identity.WorkspaceID(uuid.New())
	first, _, err := hub.Subscribe(ws, "user:a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.Subscribe(ws, "user:a", nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.Subscribe(ws, "user:a", nil); !errors.Is(err, observability.ErrTooManyStreams) {
		t.Fatalf("third stream of one caller: %v", err)
	}
	if _, _, err := hub.Subscribe(ws, "user:b", nil); err != nil {
		t.Fatalf("another caller: %v", err)
	}
	first.Close()
	if _, _, err := hub.Subscribe(ws, "user:a", nil); err != nil {
		t.Fatalf("after a close: %v", err)
	}
}

func TestChangesConfigNeedsEveryField(t *testing.T) {
	t.Parallel()
	if _, err := observability.NewChanges(nil, observability.DefaultChangesConfig(), nil, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("the default: %v", err)
	}
	for name, unset := range map[string]func(*observability.ChangesConfig){
		"retained":   func(c *observability.ChangesConfig) { c.Retained = 0 },
		"buffer":     func(c *observability.ChangesConfig) { c.Buffer = 0 },
		"per server": func(c *observability.ChangesConfig) { c.MaxSubscribers = 0 },
		"per caller": func(c *observability.ChangesConfig) { c.MaxPerPrincipal = 0 },
		"idle":       func(c *observability.ChangesConfig) { c.Idle = 0 },
		"reconnect":  func(c *observability.ChangesConfig) { c.Reconnect = 0 },
		"negative":   func(c *observability.ChangesConfig) { c.Reconnect = -time.Second },
	} {
		cfg := observability.DefaultChangesConfig()
		unset(&cfg)
		if _, err := observability.NewChanges(nil, cfg, nil, slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("%s: accepted %+v", name, cfg)
		}
	}
}

func TestChangeListenerSurvivesIdleAndRecoversFromALostConnection(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{"max_pending_tasks": 100}`)
	cfg := smallHub()
	cfg.Idle = 50 * time.Millisecond
	_, sub := runHub(t, f.pool, cfg, f.workspace)
	listener := func(not int, queries ...string) int {
		t.Helper()
		return testkit.Await(t, fmt.Sprintf("an idle listener connection last ran one of %q", queries), func() (int, bool) {
			var pid int
			err := f.pool.QueryRow(t.Context(), `select pid from pg_stat_activity
				where datname = current_database() and pid not in (pg_backend_pid(), $2) and query like any($1) and state = 'idle'`, queries, not).Scan(&pid)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				t.Fatal(err)
			}
			return pid, err == nil
		})
	}
	pid := listener(0, "select 1")
	f.submit(1)
	nextEvent(t, sub)
	if reason := sub.TakeReset(); reason != "" {
		t.Fatalf("idle checks reset the stream: %s", reason)
	}

	dbtest.Exec(t, f.pool, "select pg_terminate_backend($1)", pid)
	select {
	case <-sub.Reset():
	case <-time.After(10 * time.Second):
		t.Fatal("a lost listener did not reset the stream")
	}
	if reason := sub.TakeReset(); reason != observability.ResetMissed {
		t.Fatalf("reset reason %q", reason)
	}
	listener(pid, "listen %", "select 1")
	f.submit(1)
	nextEvent(t, sub)
}

package hostsession

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func TestReplacingAWatchKeepsItsWakeUp(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	listener := database.NewListener(pool, slog.New(slog.DiscardHandler), database.ChannelImageBuild)
	var w watch
	defer w.set(listener)
	w.set(listener, "")
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = listener.Run(ctx) })
	t.Cleanup(func() { cancel(); wg.Wait() })
	select {
	case <-w.wake:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener did not start")
	}
	key := images.ReplicasConfirmed("us-east-2")
	if _, err := pool.Exec(t.Context(), "select pg_notify($1, $2)", string(database.ChannelImageBuild), key); err != nil {
		t.Fatal(err)
	}
	testkit.Eventually(t, "the notification arrives", func() bool { return len(w.wake) > 0 })
	if !w.set(listener, key) {
		t.Fatal("the wake-up the replaced subscription held was lost")
	}
	if w.set(listener, key) {
		t.Fatal("an unchanged watch reported a wake-up")
	}
}

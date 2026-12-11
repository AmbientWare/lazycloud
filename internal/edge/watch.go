package edge

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/sync/errgroup"

	"github.com/AmbientWare/lazycloud/internal/database"
)

const (
	channelRoute    database.Channel = "lc_route"
	channelEndpoint database.Channel = "lc_endpoint"
)

const routeDebounce = 50 * time.Millisecond

func (e *Edge) watch(ctx context.Context) error {
	return database.Listen(ctx, database.ListenLoop{
		Pool: e.session, Logger: e.logger, Name: "edge", Channels: []database.Channel{channelRoute, channelEndpoint},
		Reconnect: database.DefaultReconnect, Serve: e.serveChanges,
	})
}

func (e *Edge) serveChanges(ctx context.Context, conn *pgx.Conn) error {
	if err := e.reloadRoutes(ctx); err != nil {
		return err
	}
	e.refreshAll()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	notes := make(chan *pgconn.Notification)
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		for {
			n, err := conn.WaitForNotification(gctx)
			if err != nil {
				return fmt.Errorf("wait for notification: %w", err)
			}
			select {
			case notes <- n:
			case <-gctx.Done():
				return nil
			}
		}
	})
	g.Go(func() error {
		var debounce <-chan time.Time
		for {
			select {
			case <-gctx.Done():
				return nil
			case n := <-notes:
				switch n.Channel {
				case string(channelRoute):
					if debounce == nil {
						debounce = time.After(routeDebounce)
					}
				case string(channelEndpoint):
					if id, err := uuid.Parse(n.Payload); err == nil {
						e.markChanged(id)
						e.podWaits.wake(id)
					}
				}
			case <-debounce:
				debounce = nil
				if err := e.reloadRoutes(gctx); err != nil {
					return err
				}
			}
		}
	})
	if err := g.Wait(); err != nil {
		return fmt.Errorf("watch changes: %w", err)
	}
	return nil
}

func (e *Edge) reloadRoutes(ctx context.Context) error {
	e.reloading.Lock()
	defer e.reloading.Unlock()
	return e.reloadLocked(ctx)
}

func (e *Edge) reloadLocked(ctx context.Context) error {
	started := time.Now()
	routes, err := e.loadRoutes(ctx)
	if err != nil {
		return err
	}
	previous := e.routes.Swap(routes)
	e.reloadStarted = started
	e.endReplacedWindows(previous, routes)
	return nil
}

// endReplacedWindows ends the keep-warm window of each release a deploy
// replaced: the requests it still serves count while they run and keep
// nothing warm after. A release made active again keeps warm as its spec
// says.
func (e *Edge) endReplacedWindows(previous, next *routeTable) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, before := range previous.byID {
		after := next.byID[id]
		if before.active == nil || (after != nil && after.active != nil && after.active.id == before.active.id) {
			continue
		}
		if l := e.loads[before.active.id]; l != nil {
			l.keepWarm = 0
		}
		if after != nil && after.active != nil {
			if l := e.loads[after.active.id]; l != nil {
				l.keepWarm = after.active.keepWarm
			}
		}
	}
}

func (e *Edge) reloadOnMiss(ctx context.Context, since time.Time) error {
	e.reloading.Lock()
	defer e.reloading.Unlock()
	if e.reloadStarted.After(since) {
		return nil
	}
	if wait := e.missReload - time.Since(e.reloadStarted); wait > 0 {
		e.reloading.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
		e.reloading.Lock()
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("wait to reload routes: %w", err)
		}
		if e.reloadStarted.After(since) {
			return nil
		}
	}
	return e.reloadLocked(ctx)
}

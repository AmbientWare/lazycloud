package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
)

type databaseLoops struct {
	databases *databases.Databases
	changed   <-chan struct{}
	nodes     <-chan struct{}
	leading   func() bool
	logger    *slog.Logger
}

func newDatabaseLoops(owner *databases.Databases, listener *database.Listener, leading func() bool, logger *slog.Logger) (*databaseLoops, func()) {
	changed, cancelChanged := listener.Subscribe(databases.Channel, "")
	nodes, cancelNodes := listener.Subscribe(databases.Channel, "")
	return &databaseLoops{databases: owner, changed: changed, nodes: nodes, leading: leading, logger: logger}, func() {
		cancelChanged()
		cancelNodes()
	}
}

func (d *databaseLoops) loops(t ticks) []loop {
	return []loop{
		{name: "database_status", cadence: cadence{every: t.hostLoss, quiet: true}, wake: d.changed, watch: tracked,
			pass: steps(d.logger, step{what: "database status pass", do: discard(d.databases.AnnounceStatus)})},
		ledByLeader(loop{name: "database_clusters", watch: timedOnly, wake: d.nodes, cadence: cadence{every: t.hostLoss}},
			d.leading, d.logger, "database cluster pass", func(ctx context.Context, logger *slog.Logger) (*time.Time, error) {
				result, err := d.databases.SettleClusters(ctx, logger)
				return result.Again, err
			}),
		{name: "database_credentials", cadence: cadence{every: t.reconcile}, watch: tracked,
			pass: steps(d.logger, step{what: "database credentials pass", do: discard(d.databases.TakeUpCredentials)})},
		{name: "database_backups", cadence: cadence{every: t.reconcile}, watch: tracked,
			pass: steps(d.logger, step{what: "database backup pass", do: discard(d.databases.TakeBackups)})},
	}
}

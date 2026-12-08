package main

import (
	"log/slog"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/databases"
)

type databaseLoops struct {
	databases *databases.Databases
	changed   <-chan struct{}
	logger    *slog.Logger
}

func newDatabaseLoops(owner *databases.Databases, listener *database.Listener, logger *slog.Logger) (*databaseLoops, func()) {
	changed, cancel := listener.Subscribe(databases.Channel, "")
	return &databaseLoops{databases: owner, changed: changed, logger: logger}, cancel
}

func (d *databaseLoops) loops(t ticks) []loop {
	return []loop{
		{name: "database_status", cadence: cadence{every: t.hostLoss, quiet: true}, wake: d.changed, watch: tracked,
			pass: steps(d.logger, step{what: "database status pass", do: discard(d.databases.AnnounceStatus)})},
		{name: "database_backups", cadence: cadence{every: t.reconcile}, watch: tracked,
			pass: steps(d.logger, step{what: "database backup pass", do: discard(d.databases.TakeBackups)})},
	}
}

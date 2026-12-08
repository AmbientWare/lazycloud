package main

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

type blockVolumeLoops struct {
	storage *storage.Storage
	session *pgxpool.Pool
	wake    <-chan struct{}
	logger  *slog.Logger
}

func newBlockVolumeLoops(store *storage.Storage, session *pgxpool.Pool, listener *database.Listener, logger *slog.Logger) (*blockVolumeLoops, func()) {
	wake, cancel := listener.Subscribe(database.ChannelBlockVolume, "")
	return &blockVolumeLoops{storage: store, session: session, wake: wake, logger: logger}, cancel
}

func (b *blockVolumeLoops) loops(t ticks) []loop {
	return []loop{
		{name: "block_volumes", cadence: cadence{every: t.tick, quiet: true}, wake: b.wake, watch: tracked, pass: func(ctx context.Context) bool {
			result, err := b.storage.ActuateBlockVolumes(ctx, b.session, b.logger)
			if err != nil && ctx.Err() == nil {
				b.logger.ErrorContext(ctx, "block volume pass", "error", err)
			}
			return result.Skipped || result.More
		}},
		{name: "block_storage_report", cadence: cadence{every: t.reconcile}, watch: tracked, pass: steps(b.logger,
			step{what: "block storage report incomplete", warn: true, do: discard(b.storage.ReportUnknownBlockStorage)})},
	}
}

package billing

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/batch"
)

const (
	hostEgressFlush      = 5 * time.Second
	hostEgressQueue      = 512
	maxHostEgressPending = 20_000
	hostEgressFinalFlush = 5 * time.Second
)

type EgressCount struct {
	Host      uuid.UUID
	Container uuid.UUID
	Counter   uuid.UUID
	Bytes     uint64
}

type HostEgress struct {
	pool    *pgxpool.Pool
	reports chan []EgressCount
	logger  *slog.Logger
}

func NewHostEgress(pool *pgxpool.Pool, logger *slog.Logger) *HostEgress {
	return &HostEgress{pool: pool, reports: make(chan []EgressCount, hostEgressQueue), logger: logger}
}

func (h *HostEgress) Offer(counts []EgressCount) bool {
	if len(counts) == 0 {
		return true
	}
	select {
	case h.reports <- counts:
		return true
	default:
		return false
	}
}

func (h *HostEgress) Run(ctx context.Context) error {
	pending := map[uuid.UUID]EgressCount{}
	take := func(counts []EgressCount) (time.Duration, bool) {
		for _, c := range counts {
			held, ok := pending[c.Container]
			if !ok && len(pending) >= maxHostEgressPending {
				continue
			}
			if !ok || later(c, held) {
				pending[c.Container] = c
			}
		}
		return 0, false
	}
	flush := func(ctx context.Context, _ bool) {
		if len(pending) == 0 {
			return
		}
		if err := h.record(ctx, pending); err != nil {
			if ctx.Err() == nil {
				h.logger.WarnContext(ctx, "recording host egress failed; retrying", "containers", len(pending), "error", err)
			}
			return
		}
		clear(pending)
	}
	batch.Run(ctx, h.reports, hostEgressFlush, hostEgressFinalFlush, take, flush)
	return nil
}

func later(c, than EgressCount) bool {
	if order := bytes.Compare(c.Counter[:], than.Counter[:]); order != 0 {
		return order > 0
	}
	return c.Bytes > than.Bytes
}

func (h *HostEgress) record(ctx context.Context, pending map[uuid.UUID]EgressCount) error {
	var p AdvanceEgressCountersParams
	for _, c := range pending {
		p.ContainerIds = append(p.ContainerIds, c.Container)
		p.HostIds = append(p.HostIds, c.Host)
		p.CounterIds = append(p.CounterIds, c.Counter)
		p.Bytes = append(p.Bytes, int64(min(c.Bytes, math.MaxInt64)))
	}
	now := time.Now()
	err := pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		rows, err := New(tx).AdvanceEgressCounters(ctx, p)
		if err != nil {
			return fmt.Errorf("advance egress counters: %w", err)
		}
		for _, r := range rows {
			app, workload := r.AppID, r.WorkloadID
			if err := RecordEgress(ctx, tx, Egress{Workspace: r.WorkspaceID, App: &app, Workload: &workload, Bytes: r.Bytes, At: now}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("record host egress: %w", err)
	}
	return nil
}

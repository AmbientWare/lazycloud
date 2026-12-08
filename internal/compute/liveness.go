package compute

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LivenessTimeout is how long an online host may stay silent before it is
// lost. Placement ignores hosts silent for longer.
const LivenessTimeout = 30 * time.Second

// DatabaseLivenessTimeout is LivenessTimeout for a database's host. Losing
// one always costs a replacement, an instance boot beside the 10 to 26 s
// EC2 takes to free the volume, so it outlasts the silence of one server
// restart. EC2 keeps reporting a failed machine as running for minutes, so
// this silence is what bounds the outage of a real hardware failure.
const DatabaseLivenessTimeout = 45 * time.Second

const databaseLostGrace = 15 * time.Second

const TouchInterval = 10 * time.Second

const (
	ServerHeartbeatInterval = 5 * time.Second
	serverHeartbeatFresh    = 3 * ServerHeartbeatInterval
	ReconnectAllowance      = 30 * time.Second
	hostsReconnected        = LivenessTimeout + ReconnectAllowance
)

func BeatServer(ctx context.Context, db DBTX, server uuid.UUID) error {
	if err := New(db).BeatServer(ctx, BeatServerParams{ServerID: server, FreshSeconds: serverHeartbeatFresh.Seconds()}); err != nil {
		return fmt.Errorf("write server heartbeat: %w", err)
	}
	return nil
}

func RunServerHeartbeat(ctx context.Context, db DBTX, logger *slog.Logger) error {
	server := uuid.New()
	defer func() {
		stopped, cancel := context.WithTimeout(context.WithoutCancel(ctx), ServerHeartbeatInterval)
		defer cancel()
		if err := New(db).DeleteServerHeartbeat(stopped, server); err != nil {
			logger.WarnContext(ctx, "delete server heartbeat", "error", err)
		}
	}()
	ticker := time.NewTicker(ServerHeartbeatInterval)
	defer ticker.Stop()
	for {
		if err := BeatServer(ctx, db, server); err != nil && ctx.Err() == nil {
			logger.ErrorContext(ctx, "server heartbeat", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// StaleHost is an online host whose last report is older than
// LivenessTimeout.
type StaleHost struct {
	ID         HostID
	LastSeenAt time.Time
}

// StaleHosts returns up to limit stale hosts ordered by last report, starting
// after the cursor host. Pass nil to start from the oldest.
func StaleHosts(ctx context.Context, db DBTX, after *StaleHost, limit int32) ([]StaleHost, error) {
	params := StaleHostsParams{
		TimeoutSeconds: LivenessTimeout.Seconds(), DatabaseTimeoutSeconds: DatabaseLivenessTimeout.Seconds(), BatchSize: limit,
		HeartbeatSeconds: serverHeartbeatFresh.Seconds(), ServingSeconds: hostsReconnected.Seconds(),
	}
	if after != nil {
		params.AfterSeenAt, params.AfterID = after.LastSeenAt, uuid.UUID(after.ID)
	}
	rows, err := New(db).StaleHosts(ctx, params)
	if err != nil {
		return nil, fmt.Errorf("list stale hosts: %w", err)
	}
	hosts := make([]StaleHost, 0, len(rows))
	for _, row := range rows {
		hosts = append(hosts, StaleHost{ID: HostID(row.ID), LastSeenAt: *row.LastSeenAt})
	}
	return hosts, nil
}

// MarkLost moves a host that is still online and stale to lost in tx and
// reports whether it did. The caller stops the host's containers in the same
// transaction.
func MarkLost(ctx context.Context, tx pgx.Tx, host HostID) (bool, error) {
	n, err := New(tx).MarkHostLost(ctx, MarkHostLostParams{
		ID: uuid.UUID(host), TimeoutSeconds: LivenessTimeout.Seconds(), DatabaseTimeoutSeconds: DatabaseLivenessTimeout.Seconds(),
		HeartbeatSeconds: serverHeartbeatFresh.Seconds(), ServingSeconds: hostsReconnected.Seconds(),
	})
	if err != nil {
		return false, fmt.Errorf("mark host %s lost: %w", host, err)
	}
	return n == 1, nil
}

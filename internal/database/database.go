// Package database opens PostgreSQL pools, applies the migration chain and
// fans out NOTIFY wake-ups. PostgreSQL is the durable authority; owners keep
// their own queries.
package database

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// preparedStatements bounds the statements each connection keeps prepared
// on the server, least recently used out first. A prepared statement holds
// about 30 KB of server memory before its plan, and the control plane has
// over 900 queries, so pgx's default of 512 lets every connection grow to
// tens of megabytes and starve a small database of memory.
const preparedStatements = 100

// Open connects a pool and checks the server is reachable.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	config.ConnConfig.StatementCacheCapacity = preparedStatements
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("open database pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return pool, nil
}

// OpenMigrated opens a control-plane process's pools and applies the
// migration chain. pool serves queries. session holds state that lives in
// a connection's session: LISTEN, session advisory locks and the migration
// lock. A transaction pooler runs a session's later statements on other
// backends, where that state is gone, so sessionURL names a direct
// connection; an empty sessionURL uses pool. closePools releases both.
func OpenMigrated(ctx context.Context, url, sessionURL string) (pool, session *pgxpool.Pool, closePools func(), err error) {
	if url == "" {
		return nil, nil, nil, errors.New("the database URL is required: set LAZYCLOUD_DATABASE_URL")
	}
	if pool, err = Open(ctx, url); err != nil {
		return nil, nil, nil, err
	}
	session, closePools = pool, pool.Close
	if sessionURL != "" {
		if session, err = Open(ctx, sessionURL); err != nil {
			pool.Close()
			return nil, nil, nil, fmt.Errorf("session pool: %w", err)
		}
		closePools = func() { session.Close(); pool.Close() }
	}
	if err := Migrate(ctx, session); err != nil {
		closePools()
		return nil, nil, nil, fmt.Errorf("migrate: %w", err)
	}
	return pool, session, closePools, nil
}

// Notify queues a wake-up that PostgreSQL delivers when tx commits.
func Notify(ctx context.Context, tx pgx.Tx, channel Channel, payload string) error {
	if _, err := tx.Exec(ctx, "select pg_notify($1, $2)", string(channel), payload); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

// PostgreSQL rejects a NOTIFY payload of 8000 bytes or more.
const maxPayloadBytes = 7999

// NotifyAll queues a wake-up for each distinct payload in one statement,
// packed into as few notifications as maxPayloadBytes allows. Every
// notifying commit writes its notifications under one shared lock, so
// fewer notifications hold it for less time.
func NotifyAll(ctx context.Context, tx pgx.Tx, channel Channel, payloads []string) error {
	if len(payloads) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(payloads))
	var packed []string
	var b strings.Builder
	for _, p := range payloads {
		if strings.Contains(p, payloadSeparator) {
			return fmt.Errorf("notify %s: key %q holds the payload separator", channel, p)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		if b.Len() > 0 && b.Len()+len(payloadSeparator)+len(p) > maxPayloadBytes {
			packed = append(packed, b.String())
			b.Reset()
		}
		if b.Len() > 0 {
			b.WriteString(payloadSeparator)
		}
		b.WriteString(p)
	}
	packed = append(packed, b.String())
	if _, err := tx.Exec(ctx, "select pg_notify($1, p) from unnest($2::text[]) p", string(channel), packed); err != nil {
		return fmt.Errorf("notify %s: %w", channel, err)
	}
	return nil
}

package database

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/migrations"
)

const migrationLock = 7_302_114_001

// ErrMigrationChanged means a deployed migration file no longer matches the
// digest recorded when it was applied. Deployed revisions are frozen.
var ErrMigrationChanged = errors.New("applied migration changed")

// Online starts a migration that builds or drops indexes concurrently, so
// writers are not blocked. It runs outside a transaction, one statement at a
// time, split where a line ends in a semicolon. A failed apply is not
// recorded and runs whole again, so each statement must be safe to repeat: a
// failed build leaves an invalid index that the file drops before it builds.
const Online = "-- online\n"

// Migrate applies every migration in migrations.Files that has not run yet,
// each in its own transaction unless it is Online.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	if err := lockMigrations(ctx, conn); err != nil {
		conn.Release()
		return err
	}
	defer unlockOrClose(context.WithoutCancel(ctx), conn)

	if _, err := conn.Exec(ctx, `create table if not exists schema_migrations (
		name text primary key,
		sha256 bytea not null,
		applied_at timestamptz not null default now()
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied := map[string][]byte{}
	rows, err := conn.Query(ctx, "select name, sha256 from schema_migrations")
	if err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}
	for rows.Next() {
		var name string
		var digest []byte
		if err := rows.Scan(&name, &digest); err != nil {
			rows.Close()
			return fmt.Errorf("scan applied migration: %w", err)
		}
		applied[name] = digest
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read applied migrations: %w", err)
	}

	names, err := fs.Glob(migrations.Files, "*.sql")
	if err != nil {
		return fmt.Errorf("list migrations: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		body, err := fs.ReadFile(migrations.Files, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		digest := sha256.Sum256(body)
		if recorded, ok := applied[name]; ok {
			if string(recorded) != string(digest[:]) {
				return fmt.Errorf("%w: %s", ErrMigrationChanged, name)
			}
			continue
		}
		apply := func(db interface {
			Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
		}, statements ...string) error {
			for _, statement := range statements {
				if _, err := db.Exec(ctx, statement); err != nil {
					return fmt.Errorf("apply: %w", err)
				}
			}
			if _, err := db.Exec(ctx, "insert into schema_migrations (name, sha256) values ($1, $2)", name, digest[:]); err != nil {
				return fmt.Errorf("record: %w", err)
			}
			return nil
		}
		if online, ok := strings.CutPrefix(string(body), Online); ok {
			err = apply(conn, strings.SplitAfter(strings.TrimSpace(online), ";\n")...)
		} else {
			err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return apply(tx, string(body)) })
		}
		if err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

const migrationLockRetry = 250 * time.Millisecond

// lockMigrations takes the migration lock between short attempts: a session
// blocked in pg_advisory_lock holds a transaction open, and a concurrent
// index build waits for every open transaction, so a blocked waiter would
// deadlock with an online migration that holds the lock.
func lockMigrations(ctx context.Context, conn *pgxpool.Conn) error {
	for {
		var locked bool
		if err := conn.QueryRow(ctx, "select pg_try_advisory_lock($1)", migrationLock).Scan(&locked); err != nil {
			return fmt.Errorf("lock migrations: %w", err)
		}
		if locked {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("lock migrations: %w", ctx.Err())
		case <-time.After(migrationLockRetry):
		}
	}
}

func unlockOrClose(ctx context.Context, conn *pgxpool.Conn) {
	if _, err := conn.Exec(ctx, "select pg_advisory_unlock($1)", migrationLock); err != nil {
		_ = conn.Hijack().Close(ctx)
		return
	}
	conn.Release()
}

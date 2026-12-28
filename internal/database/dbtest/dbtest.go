// Package dbtest gives owner tests their own migrated PostgreSQL database on
// the compose.test.yaml server.
package dbtest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/migrations"
)

const defaultURL = "postgres://lazycloud:lazycloud@127.0.0.1:15442/postgres?sslmode=disable"

type template struct {
	once sync.Once
	name string
	err  error
}

var shared template

const staleAfter = 6 * time.Hour

const chainPrefix = "template_chain_"

var swept sync.Once

// New creates an empty migrated database, returns a pool on it and drops it
// when the test ends. Set LAZYCLOUD_TEST_DATABASE_URL to use another server.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	base, admin := connect(t)
	defer func() { _ = admin.Close(context.WithoutCancel(t.Context())) }()
	return clone(t, base, admin, migrated(t, admin, base))
}

var prepared = struct {
	sync.Mutex
	templates map[string]*template
}{templates: map[string]*template{}}

// NewPrepared is New over a database that prepare filled once per test
// binary and key, such as with work every test of a suite would repeat.
// prepare's pool closes before the first clone.
func NewPrepared(t testing.TB, key string, prepare func(context.Context, *pgxpool.Pool) error) *pgxpool.Pool {
	t.Helper()
	base, admin := connect(t)
	defer func() { _ = admin.Close(context.WithoutCancel(t.Context())) }()
	chain := migrated(t, admin, base)
	prepared.Lock()
	tmpl, ok := prepared.templates[key]
	if !ok {
		tmpl = &template{}
		prepared.templates[key] = tmpl
	}
	prepared.Unlock()
	tmpl.once.Do(func() {
		tmpl.name = "template_" + randomSuffix()
		if _, tmpl.err = admin.Exec(t.Context(), fmt.Sprintf("create database %s template %s", tmpl.name, chain)); tmpl.err != nil {
			return
		}
		pool, err := database.Open(t.Context(), withDatabase(base, tmpl.name))
		if err != nil {
			tmpl.err = err
			return
		}
		defer pool.Close()
		tmpl.err = prepare(t.Context(), pool)
	})
	if tmpl.err != nil {
		t.Fatalf("prepare template database %s: %v", key, tmpl.err)
	}
	return clone(t, base, admin, tmpl.name)
}

func migrated(t testing.TB, admin *pgx.Conn, base string) string {
	t.Helper()
	shared.once.Do(func() { shared.name, shared.err = migrateTemplate(t.Context(), admin, base) })
	if shared.err != nil {
		t.Fatalf("migrate template database: %v", shared.err)
	}
	return shared.name
}

func connect(t testing.TB) (string, *pgx.Conn) {
	t.Helper()
	base := os.Getenv("LAZYCLOUD_TEST_DATABASE_URL")
	if base == "" {
		base = defaultURL
	}
	admin, err := pgx.Connect(t.Context(), base)
	if err != nil {
		t.Fatalf("connect to test postgres (docker compose -f compose.test.yaml up -d --wait): %v", err)
	}
	swept.Do(func() { sweep(t, admin) })
	return base, admin
}

// sweep drops the databases earlier binaries made more than staleAfter ago
// and the chain templates unused as long.
func sweep(t testing.TB, admin *pgx.Conn) {
	t.Helper()
	rows, err := admin.Query(t.Context(), "select datname from pg_database where datname ~ '^(template|test)_[0-9]+_'")
	if err != nil {
		t.Fatalf("list test databases: %v", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("list test databases: %v", err)
	}
	cutoff := time.Now().Add(-staleAfter).Unix()
	for _, name := range names {
		made, err := strconv.ParseInt(strings.Split(name, "_")[1], 10, 64)
		if err != nil || made >= cutoff {
			continue
		}
		if _, err := admin.Exec(t.Context(), fmt.Sprintf("drop database if exists %s with (force)", name)); err != nil {
			t.Fatalf("drop stale test database %s: %v", name, err)
		}
	}
	rows, err = admin.Query(t.Context(), "select datname from pg_database where starts_with(datname, $1)", chainPrefix)
	if err != nil {
		t.Fatalf("list chain templates: %v", err)
	}
	chains, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("list chain templates: %v", err)
	}
	for _, name := range chains {
		if err := dropUnused(t.Context(), admin, name, cutoff); err != nil {
			t.Fatalf("drop unused chain template %s: %v", name, err)
		}
	}
}

func dropUnused(ctx context.Context, admin *pgx.Conn, name string, cutoff int64) error {
	unlock, err := lockChain(ctx, admin, name)
	if err != nil {
		return err
	}
	defer unlock()
	var used *string
	if err := admin.QueryRow(ctx, "select shobj_description(oid, 'pg_database') from pg_database where datname = $1", name).Scan(&used); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read last use: %w", err)
	}
	if used != nil {
		if at, err := strconv.ParseInt(*used, 10, 64); err == nil && at >= cutoff {
			return nil
		}
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("drop database if exists %s with (force)", name)); err != nil {
		return fmt.Errorf("drop: %w", err)
	}
	return nil
}

func lockChain(ctx context.Context, admin *pgx.Conn, name string) (func(), error) {
	if _, err := admin.Exec(ctx, "select pg_advisory_lock(hashtext($1))", name); err != nil {
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	return func() { _, _ = admin.Exec(context.WithoutCancel(ctx), "select pg_advisory_unlock(hashtext($1))", name) }, nil
}

func clone(t testing.TB, base string, admin *pgx.Conn, template string) *pgxpool.Pool {
	t.Helper()
	ctx := t.Context()
	name := "test_" + randomSuffix()
	if _, err := admin.Exec(ctx, fmt.Sprintf("create database %s template %s", name, template)); err != nil {
		t.Fatalf("create test database: %v", err)
	}
	pool, err := database.Open(ctx, withDatabase(base, name))
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
		ctx := context.Background()
		conn, err := pgx.Connect(ctx, base)
		if err != nil {
			t.Errorf("connect to drop test database: %v", err)
			return
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, err := conn.Exec(ctx, fmt.Sprintf("drop database if exists %s with (force)", name)); err != nil {
			t.Errorf("drop test database: %v", err)
		}
	})
	return pool
}

// migrateTemplate returns the template of this tree's migration chain,
// which every binary of the chain shares, and records this use for sweep.
// The first binary migrates it under a sweepable name and publishes it by
// renaming, so no binary clones a half-migrated template.
func migrateTemplate(ctx context.Context, admin *pgx.Conn, base string) (string, error) {
	digest, err := chainDigest()
	if err != nil {
		return "", err
	}
	name := chainPrefix + digest
	unlock, err := lockChain(ctx, admin, name)
	if err != nil {
		return "", err
	}
	defer unlock()
	var exists bool
	if err := admin.QueryRow(ctx, "select exists (select from pg_database where datname = $1)", name).Scan(&exists); err != nil {
		return "", fmt.Errorf("find template: %w", err)
	}
	if !exists {
		building := "template_" + randomSuffix()
		if _, err := admin.Exec(ctx, "create database "+building); err != nil {
			return "", fmt.Errorf("create template: %w", err)
		}
		pool, err := database.Open(ctx, withDatabase(base, building))
		if err != nil {
			return "", err
		}
		err = database.Migrate(ctx, pool)
		pool.Close()
		if err != nil {
			return "", err
		}
		if _, err := admin.Exec(ctx, fmt.Sprintf("alter database %s rename to %s", building, name)); err != nil {
			return "", fmt.Errorf("publish template: %w", err)
		}
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("comment on database %s is '%d'", name, time.Now().Unix())); err != nil {
		return "", fmt.Errorf("record template use: %w", err)
	}
	return name, nil
}

func chainDigest() (string, error) {
	h := sha256.New()
	err := fs.WalkDir(migrations.Files, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(migrations.Files, path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		h.Write([]byte(path + "\x00" + strconv.Itoa(len(data)) + "\x00"))
		h.Write(data)
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("read migrations: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// Four connections per pool keep parallel tests and packages within the
// server's max_connections.
func withDatabase(base, name string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	u.Path = "/" + name
	query := u.Query()
	query.Set("pool_max_conns", "4")
	u.RawQuery = query.Encode()
	return u.String()
}

func randomSuffix() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return strconv.FormatInt(time.Now().Unix(), 10) + "_" + hex.EncodeToString(b[:])
}

// WaitForLockWaits waits until at least want statements in pool's database
// wait on a lock.
func WaitForLockWaits(t testing.TB, pool *pgxpool.Pool, want int) {
	t.Helper()
	WaitForLockWaitsOr(t, pool, want, func() bool { return false })
}

// WaitForLockWaitsOr is WaitForLockWaits for work that may finish without
// waiting: it also returns once done reports so.
func WaitForLockWaitsOr(t testing.TB, pool *pgxpool.Pool, want int, done func() bool) {
	t.Helper()
	testkit.Await(t, fmt.Sprintf("%d statements wait on a lock", want), func() (int, bool) {
		var n int
		if err := pool.QueryRow(t.Context(), "select count(*) from pg_stat_activity where datname = current_database() and wait_event_type = 'Lock'").Scan(&n); err != nil {
			t.Fatalf("count lock waits: %v", err)
		}
		return n, n >= want || done()
	})
}

// DecideDuring runs decide while change is uncommitted, commits change once
// decide waits on its locks, and returns decide's error.
func DecideDuring(t testing.TB, pool *pgxpool.Pool, change func(pgx.Tx) error, decide func() error) error {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	if err := change(tx); err != nil {
		t.Fatal(err)
	}
	decided := make(chan error, 1)
	go func() { decided <- decide() }()
	WaitForLockWaits(t, pool, 1)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	return <-decided
}

// Exec runs sql in pool and fails t if it errs.
func Exec(t testing.TB, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// One returns the one value sql yields in pool and fails t if it errs.
func One[T any](t testing.TB, pool *pgxpool.Pool, sql string, args ...any) T {
	t.Helper()
	var v T
	if err := pool.QueryRow(t.Context(), sql, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// NewListener is a listener on channels that runs until the test ends.
func NewListener(t testing.TB, pool *pgxpool.Pool, channels ...database.Channel) *database.Listener {
	t.Helper()
	listener := database.NewListener(pool, slog.New(slog.DiscardHandler), channels...)
	ctx, stop := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { _ = listener.Run(ctx) })
	t.Cleanup(func() { stop(); running.Wait() })
	return listener
}

// Listen holds a connection of pool listening on channels and returns a
// function that waits for its next notification, failing t if none comes.
func Listen(t testing.TB, pool *pgxpool.Pool, channels ...database.Channel) func() *pgconn.Notification {
	t.Helper()
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Release)
	for _, channel := range channels {
		if _, err := conn.Exec(t.Context(), "listen "+pgx.Identifier{string(channel)}.Sanitize()); err != nil {
			t.Fatal(err)
		}
	}
	return func() *pgconn.Notification {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), testkit.WaitLimit)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			t.Fatalf("wait for a notification on %v: %v", channels, err)
		}
		return n
	}
}

// Traced is a pool on pool's database, closed when the test ends, whose
// connections report every statement to tracer.
func Traced(t testing.TB, pool *pgxpool.Pool, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	cfg := pool.Config()
	cfg.ConnConfig.Tracer = tracer
	traced, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	return traced
}

// StatementCounter is a tracer that counts the statements started.
type StatementCounter struct{ N atomic.Int64 }

func (s *StatementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.N.Add(1)
	return ctx
}

func (*StatementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

package database_test

import (
	"errors"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
	"github.com/AmbientWare/lazycloud/migrations"
)

func TestOnlineMigrationsBuildTheirIndexesWhileOtherProcessesWaitToMigrate(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	files, err := fs.Glob(migrations.Files, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	built := regexp.MustCompile(`(?m)^create index concurrently if not exists (\w+)`)
	var online, want []string
	for _, name := range files {
		body, err := fs.ReadFile(migrations.Files, name)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(body), database.Online) {
			continue
		}
		online = append(online, name)
		for _, match := range built.FindAllStringSubmatch(string(body), -1) {
			want = append(want, match[1])
		}
	}
	if len(want) == 0 {
		t.Fatal("no online migration builds an index; want the ones the log retention indexes are in")
	}
	kept := dbtest.One[[]uint32](t, pool, "select array_agg(oid order by relname)::oid[] from pg_class where relname = any($1::text[]) and relname <> $2", want, want[0])
	dbtest.Exec(t, pool, "update pg_index set indisvalid = false where indexrelid = $1::regclass", want[0])
	dbtest.Exec(t, pool, "delete from schema_migrations where name = any($1::text[])", online)
	holder, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(t.Context(), "select pg_advisory_lock($1)", database.MigrationLock); err != nil {
		t.Fatal(err)
	}
	migrated := make(chan error, 2)
	for range 2 {
		go func() { migrated <- database.Migrate(t.Context(), pool) }()
	}
	testkit.Await(t, "two processes wait to migrate", func() (int, bool) {
		n := dbtest.One[int](t, pool, `
select count(*) from pg_stat_activity
where datname = current_database() and pid <> $1 and query like 'select pg_%advisory_lock($1)'`, holder.Conn().PgConn().PID())
		return n, n == 2
	})
	if _, err := holder.Exec(t.Context(), "select pg_advisory_unlock($1)", database.MigrationLock); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-migrated; err != nil {
			t.Fatalf("apply the online migrations again: %v", err)
		}
	}
	if again := dbtest.One[[]uint32](t, pool, "select array_agg(oid order by relname)::oid[] from pg_class where relname = any($1::text[]) and relname <> $2", want, want[0]); !slices.Equal(again, kept) {
		t.Fatalf("applying the online migrations again rebuilt valid indexes: %v, were %v", again, kept)
	}
	valid := dbtest.One[int](t, pool, `
select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid
where c.relname = any($1::text[]) and i.indisvalid`, want)
	if valid != len(want) {
		t.Fatalf("%d of the %d indexes online migrations build are valid: %v", valid, len(want), want)
	}
}

func TestMigrateIsRepeatableAndRefusesAChangedMigration(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	if err := database.Migrate(t.Context(), pool); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	files, err := fs.Glob(migrations.Files, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	var applied int
	if err := pool.QueryRow(t.Context(), "select count(*) from schema_migrations").Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != len(files) {
		t.Fatalf("%d migrations recorded, want each of the %d files once", applied, len(files))
	}

	if _, err := pool.Exec(t.Context(), "update schema_migrations set sha256 = sha256('edited') where name = $1", files[0]); err != nil {
		t.Fatal(err)
	}
	if err := database.Migrate(t.Context(), pool); !errors.Is(err, database.ErrMigrationChanged) {
		t.Fatalf("migrate over a changed migration: %v, want ErrMigrationChanged", err)
	}
}

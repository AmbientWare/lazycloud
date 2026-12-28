package secrets_test

import (
	"bytes"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
)

func TestSecretLifecycle(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	s := secretstest.New(t, pool)
	ws := identity.WorkspaceID(dbtest.NewWorkspace(t, pool, "acme"))

	if _, err := s.Create(ctx, ws, "API_TOKEN", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, ws, "API_TOKEN", "again"); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("duplicate create = %v", err)
	}
	if _, err := s.Update(ctx, ws, "API_TOKEN", "second"); err != nil {
		t.Fatal(err)
	}
	if _, value, err := s.Reveal(ctx, ws, "API_TOKEN"); err != nil || value != "second" {
		t.Fatalf("reveal = %q, %v", value, err)
	}
	var missing *secrets.NotFoundError
	if _, err := s.Update(ctx, ws, "OTHER", "x"); !errors.As(err, &missing) || missing.Name != "OTHER" {
		t.Fatalf("update of a missing secret = %v", err)
	}
	if _, err := s.Set(ctx, ws, "OTHER", "upserted"); err != nil {
		t.Fatal(err)
	}
	values, err := s.Resolve(ctx, ws, []string{"API_TOKEN", "OTHER"})
	if err != nil || values["API_TOKEN"] != "second" || values["OTHER"] != "upserted" {
		t.Fatalf("resolve = %v, %v", values, err)
	}
	if _, err := s.Resolve(ctx, ws, []string{"API_TOKEN", "ABSENT"}); !errors.As(err, &missing) || missing.Name != "ABSENT" {
		t.Fatalf("resolve with a missing name = %v", err)
	}
	if _, err := s.Set(ctx, ws, "LAZYCLOUD_TOKEN", "x"); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("reserved name = %v", err)
	}
	if err := s.Delete(ctx, ws, "OTHER"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, ws, "OTHER"); !errors.As(err, &missing) {
		t.Fatalf("second delete = %v", err)
	}

	for _, name := range []string{"C", "A", "B", "D"} {
		if _, err := s.Create(ctx, ws, name, "v"); err != nil {
			t.Fatal(err)
		}
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return s.SetDatabaseSecret(ctx, tx, ws, secrets.DatabasePrefix+"ORDERS_URL", "v")
	})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	cursor := ""
	for range 10 {
		page, next, err := s.List(ctx, ws, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range page {
			names = append(names, secret.Name)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if !slices.Equal(names, []string{"A", "API_TOKEN", "B", "C", "D"}) {
		t.Fatalf("paged names = %v, want the user's own and none a database keeps", names)
	}

	other := identity.WorkspaceID(dbtest.NewWorkspace(t, pool, "other"))
	if _, err := s.Get(ctx, other, "API_TOKEN"); !errors.As(err, &missing) {
		t.Fatalf("cross-workspace get = %v", err)
	}
	if _, value, err := s.Reveal(ctx, other, "API_TOKEN"); !errors.As(err, &missing) || value != "" {
		t.Fatalf("cross-workspace reveal = %q, %v", value, err)
	}
	if values, err := s.Resolve(ctx, other, []string{"API_TOKEN"}); !errors.As(err, &missing) || len(values) != 0 {
		t.Fatalf("cross-workspace resolve = %v, %v", values, err)
	}
}

func TestASecretListsEveryWorkloadThatReceivesIt(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	s := secretstest.New(t, pool)
	ws := identity.WorkspaceID(dbtest.NewWorkspace(t, pool, "acme"))
	for _, name := range []string{"BUCKET_KEY", "BUCKET_SECRET", "API_TOKEN", "UNUSED"} {
		if _, err := s.Create(ctx, ws, name, "v"); err != nil {
			t.Fatal(err)
		}
	}
	dbtest.Exec(t, pool, `
with app as (insert into apps (workspace_id, name, state) values ($1, 'media', 'active') returning id),
     wl as (insert into workloads (app_id, kind, name, desired_state) select id, 'function', 'transcode', 'active' from app returning id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, $2::jsonb, sha256('spec'), sha256('src') from wl)
select 1`, ws, `{
  "secrets": ["API_TOKEN", "BUCKET_KEY"],
  "volumes": [
    {"name": "scratch", "mount_path": "/scratch"},
    {"name": "videos", "mount_path": "/videos", "cloud_bucket": {
      "bucket": "videos", "access_key_secret": "BUCKET_KEY", "secret_key_secret": "BUCKET_SECRET"}}
  ]}`)
	dbtest.Exec(t, pool, "update workloads w set active_release_id = r.id from releases r where r.workload_id = w.id")

	uses := map[string]int{}
	page, _, err := s.List(ctx, ws, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range page {
		uses[secret.Name] = len(secret.UsedBy)
		for _, use := range secret.UsedBy {
			if use != (secrets.Use{App: "media", Kind: "function", Workload: "transcode"}) {
				t.Fatalf("%s is used by %+v; want media's transcode function", secret.Name, use)
			}
		}
	}
	want := map[string]int{"API_TOKEN": 1, "BUCKET_KEY": 1, "BUCKET_SECRET": 1, "UNUSED": 0}
	if !maps.Equal(uses, want) {
		t.Fatalf("workloads using each secret = %v; want %v: a bucket's keys are used by the workload that mounts it", uses, want)
	}
}

func TestValuesAreSealedAndBoundToTheirName(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	key := secretstest.Key(t)
	s := secrets.NewSecrets(pool, key)
	ws := identity.WorkspaceID(dbtest.NewWorkspace(t, pool, "acme"))
	if _, err := s.Create(ctx, ws, "DB_PASSWORD", "hunter2-hunter2"); err != nil {
		t.Fatal(err)
	}
	var stored []byte
	if err := pool.QueryRow(ctx, "select wrapped_key || nonce || ciphertext from secrets").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(stored, []byte("hunter2")) {
		t.Fatal("the stored row contains the plaintext")
	}

	if _, err := pool.Exec(ctx, "update secrets set name = 'STOLEN'"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Reveal(ctx, ws, "STOLEN"); err == nil {
		t.Fatal("a renamed ciphertext opened")
	}
	if _, err := pool.Exec(ctx, "update secrets set name = 'DB_PASSWORD'"); err != nil {
		t.Fatal(err)
	}

	if _, _, err := secretstest.New(t, pool).Reveal(ctx, ws, "DB_PASSWORD"); !errors.Is(err, secrets.ErrUnknownKey) {
		t.Fatalf("reveal with another master key = %v", err)
	}
}

func TestCallersAtOnceShareOneSigningKey(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	ctx := t.Context()
	s := secretstest.New(t, pool)
	ws := identity.WorkspaceID(dbtest.NewWorkspace(t, pool, "acme"))
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, "lock table secrets in share mode"); err != nil {
		t.Fatal(err)
	}
	keys, errs := make([]string, 2), make([]error, 2)
	var wg sync.WaitGroup
	for n := range keys {
		wg.Go(func() { keys[n], errs[n] = s.SigningKey(ctx, ws) })
	}
	dbtest.WaitForLockWaits(t, pool, len(keys))
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	later, err := s.SigningKey(ctx, ws)
	if err := errors.Join(err, errs[0], errs[1]); err != nil || later == "" || keys[0] != later || keys[1] != later {
		t.Fatalf("two callers at once hold one signing key %t and a later one the same %t, %v; want one key for all", keys[0] == keys[1], keys[0] == later, err)
	}
}

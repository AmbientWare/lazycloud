package dbtest

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
)

// Waive gives users billing accounts with their usage charges waived, so
// plan limits and credit do not refuse the work of fixtures that insert
// users directly; billing tests those.
func Waive(t testing.TB, pool *pgxpool.Pool, users ...uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `
with account as (
    insert into billing_accounts (user_id, complimentary_since) select unnest($1::uuid[]), now()
)
insert into billing_balances (user_id, month_started_at, recheck_at)
select unnest($1::uuid[]), date_trunc('month', now(), 'UTC'), now() + interval '1 day'`, users)
	if err != nil {
		t.Fatalf("waive users: %v", err)
	}
}

// OwnWorkspaces gives every ownerless workspace a new owner whose usage
// charges are waived, so plan limits and credit do not refuse the work of
// fixtures that insert workspaces directly; billing tests those.
func OwnWorkspaces(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `
with ownerless as (
    select w.id as workspace_id, gen_random_uuid() as user_id
    from workspaces w
    where not exists (select 1 from workspace_members m where m.workspace_id = w.id and m.role = 'owner')
), owner as (
    insert into users (id, email) select user_id, 'owner-' || user_id || '@example.test' from ownerless returning id
), member as (
    insert into workspace_members (workspace_id, user_id, role) select workspace_id, user_id, 'owner' from ownerless
), account as (
    insert into billing_accounts (user_id, complimentary_since) select id, now() from owner
)
insert into billing_balances (user_id, month_started_at, recheck_at)
select id, date_trunc('month', now(), 'UTC'), now() + interval '1 day' from owner`)
	if err != nil {
		t.Fatalf("give workspaces their owners: %v", err)
	}
}

func NewWorkspace(t testing.TB, pool *pgxpool.Pool, name string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(t.Context(), "insert into workspaces (name) values ($1) returning id", name).Scan(&id); err != nil {
		t.Fatalf("insert workspace %s: %v", name, err)
	}
	return id
}

func NewHost(t testing.TB, pool *pgxpool.Pool, cpuMillis, memoryBytes int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(t.Context(), `
insert into hosts (name, token_hash, state, cpu_millis, memory_bytes, last_seen_at)
values ('h', sha256(gen_random_uuid()::text::bytea), 'online', $1, $2, now()) returning id`, cpuMillis, memoryBytes).Scan(&id); err != nil {
		t.Fatalf("insert host: %v", err)
	}
	return id
}

// Database describes the rows NewDatabase inserts.
type Database struct {
	Workspace uuid.UUID
	Name      string
	// Engine is postgres when empty.
	Engine apitypes.DatabaseEngine
	// Workload is the engine's workload when a test already has one; nil
	// inserts the workload in the workspace's system app, with an active
	// release of Spec.
	Workload *uuid.UUID
	// Spec is the inserted release's spec. One with no pod becomes the
	// database's own: its engine, and durable when it has a volume.
	Spec apitypes.WorkloadSpec
	// Volume is the block volume of a durable database; nil makes a cache.
	Volume *BlockVolume
	// ReplicaOf makes the row a replica node of that database, which has
	// no name of its own; nil makes a database with its name as its alias.
	ReplicaOf *uuid.UUID
}

// BlockVolume describes a database's volume.
type BlockVolume struct {
	// ID is a volume storage already made; nil inserts one from the rest.
	ID *uuid.UUID
	// Zone is empty for a volume EC2 does not hold yet.
	Region, Zone string
	EC2VolumeID  string
	SizeGiB      int32
	// AttachHost is the host a released volume stays attached to.
	AttachHost *uuid.UUID
}

type DatabaseRows struct {
	ID, App, Workload, Release, Volume uuid.UUID
}

// NewDatabase inserts a managed database as its owners leave one: a pod
// workload, a databases row, its alias and, for a durable one, its block
// volume.
func NewDatabase(t testing.TB, pool *pgxpool.Pool, d Database) DatabaseRows {
	t.Helper()
	var rows DatabaseRows
	engine, mode := d.Engine, "cache"
	if engine == "" {
		engine = apitypes.Postgres
	}
	if d.Workload != nil {
		rows.Workload = *d.Workload
		Exec(t, pool, "update workloads set kind = 'pod' where id = $1", rows.Workload)
	} else {
		spec := d.Spec
		if spec.Pod == nil {
			spec.Kind, spec.Name = apitypes.WorkloadKindPod, d.Name
			spec.Pod = &apitypes.PodSpec{
				Kind:     apitypes.PodKindDatabase,
				Database: &apitypes.PodDatabase{Engine: engine, Durable: d.Volume != nil},
			}
		}
		encoded, err := json.Marshal(spec)
		if err != nil {
			t.Fatalf("encode the spec of database %s: %v", d.Name, err)
		}
		if err := pool.QueryRow(t.Context(), `
with made as (insert into apps (workspace_id, name, state, system) values ($1, 'db', 'active', true)
              on conflict (workspace_id, name) where state <> 'deleted' do nothing returning id),
     app as (select id from made union all
             select id from apps where workspace_id = $1 and name = 'db' and state <> 'deleted' limit 1),
     wl as (insert into workloads (app_id, kind, name, desired_state, next_version)
            select id, 'pod', $2, 'active', 2 from app returning id, app_id),
     rel as (insert into releases (workload_id, version, spec, spec_digest, source_sha256)
             select id, 1, $3::jsonb, sha256('spec'), sha256('src') from wl returning id)
select wl.app_id, wl.id, rel.id from wl, rel`, d.Workspace, d.Name, string(encoded)).Scan(&rows.App, &rows.Workload, &rows.Release); err != nil {
			t.Fatalf("insert the workload of database %s: %v", d.Name, err)
		}
		Exec(t, pool, "update workloads set active_release_id = $2 where id = $1", rows.Workload, rows.Release)
	}
	major := platformimages.Major(platformimages.Postgres)
	if engine == apitypes.Valkey {
		major = platformimages.Major(platformimages.Valkey)
	}
	var volume *uuid.UUID
	if v := d.Volume; v != nil {
		mode = "durable"
		if v.ID != nil {
			rows.Volume = *v.ID
		} else {
			state := "pending"
			switch {
			case v.AttachHost != nil:
				state = "released"
			case v.Zone != "":
				state = "available"
			}
			rows.Volume = One[uuid.UUID](t, pool, `
insert into block_volumes (workspace_id, region, zone, ec2_volume_id, size_gib, target_gib, iops, throughput, state, attach_host_id)
values ($1, nullif($2, ''), nullif($3, ''), nullif($4, ''), $5, $5, 3000, 125, $6, $7) returning id`,
				d.Workspace, v.Region, v.Zone, v.EC2VolumeID, v.SizeGiB, state, v.AttachHost)
		}
		volume = &rows.Volume
	}
	rows.ID = One[uuid.UUID](t, pool, `
with made as (
    insert into databases (id, workspace_id, name, workload_id, block_volume_id, engine, major_version, mode, replica_of,
                           primary_id, sync_state)
    select fresh.id, $1, $2, $3, $4, $5, $7, $6, $8::uuid,
           case when $8::uuid is null then fresh.id end,
           case when $8::uuid is null and $5 = 'postgres' then 'solo' end
    from (select uuidv7() as id) fresh
    returning id
), named as (
    insert into pod_addresses (workspace_id, index, workload_id, alias)
    select $1, coalesce((select max(index) from pod_addresses where workspace_id = $1), 0) + 1, $3, $2
    where $8::uuid is null
    on conflict (workspace_id, alias) where alias is not null do update set workload_id = excluded.workload_id
)
select id from made`, d.Workspace, d.Name, rows.Workload, volume, string(engine), mode, major, d.ReplicaOf)
	return rows
}

func ServingServer(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	Exec(t, pool, `
insert into server_heartbeats (server_id, serving_since, seen_at)
values (uuidv7(), now() - interval '1 hour', now() + interval '1 hour')`)
}

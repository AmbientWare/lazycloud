package compute_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestMirrorBuildDemandIsThePlatforms(t *testing.T) {
	t.Parallel()
	o, _, customer := connectionFleet(t)
	owner := newUser(t, o.pool, "owner@example.com")
	conn := connected(t, o, customer, owner)
	ws := newWorkspace(t, o.pool, "connected", owner)
	dbtest.Exec(t, o.pool, "update workspaces set connection_id = $1 where id = $2", conn.ID, ws)
	build := func(mirror bool, seed string) uuid.UUID {
		return dbtest.One[uuid.UUID](t, o.pool, `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture)
    values (sha256($1::bytea), 'img_' || left(encode(sha256($1::bytea), 'hex'), 24), 'FROM x', '3.12', 'amd64') returning digest
), build as (
    insert into image_builds (image_digest, state, workspace_id, mirror, deadline_at)
    select digest, 'building', $2, $3, now() + interval '1 hour' from image returning id
)
insert into containers (workspace_id, image_build_id, state, slots, cpu_millis, memory_bytes)
select $2, id, 'pending', 1, 1000, 1 << 30 from build returning id`, []byte(seed), ws, mirror)
	}
	mirror, own := build(true, "mirror"), build(false, "own")

	planCapacity(t, o)
	buyer := func(container uuid.UUID) *uuid.UUID {
		return dbtest.One[*uuid.UUID](t, o.pool, `select h.connection_id from containers c join hosts h on h.id = c.capacity_host_id
where c.id = $1`, container)
	}
	if got := buyer(mirror); got != nil {
		t.Fatalf("the mirror build waits for a host of connection %s, want a platform host", got)
	}
	if got := buyer(own); got == nil || *got != conn.ID {
		t.Fatalf("the workspace's own build waits for a host of %v, want its connection %s", got, conn.ID)
	}
}

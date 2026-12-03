package storage_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestUnfundedWorkspaceDataIsDeletedExceptWhatIsInUse(t *testing.T) {
	t.Parallel()
	f := newFixture(t, `{}`)
	container := f.container()
	var idle, mounted, disk, held uuid.UUID
	idle = dbtest.One[uuid.UUID](t, f.pool, `insert into volumes (workspace_id, name) values ($1, 'idle') returning id`, uuid.UUID(f.ws))
	mounted = dbtest.One[uuid.UUID](t, f.pool, `insert into volumes (workspace_id, name) values ($1, 'mounted') returning id`, uuid.UUID(f.ws))
	if _, err := f.pool.Exec(t.Context(), `insert into volume_mounts (volume_id, container_id) values ($1, $2)`, mounted, container); err != nil {
		t.Fatal(err)
	}
	disk = dbtest.One[uuid.UUID](t, f.pool, `insert into disks (workspace_id, name, size_bytes) values ($1, 'free', 1073741824) returning id`, uuid.UUID(f.ws))
	held = dbtest.One[uuid.UUID](t, f.pool, `insert into disks (workspace_id, name, size_bytes, holder_container_id, lease_token)
		values ($1, 'held', 1073741824, $2, 'lease') returning id`, uuid.UUID(f.ws), container)

	deleted, err := f.storage.DeleteUnfunded(t.Context(), f.ws)
	if err != nil || deleted != 2 {
		t.Fatalf("deleted %d: %v", deleted, err)
	}
	states := map[uuid.UUID]string{}
	rows, err := f.pool.Query(t.Context(), `select id, state from volumes union all select id, state from disks`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var state string
		if err := rows.Scan(&id, &state); err != nil {
			t.Fatal(err)
		}
		states[id] = state
	}
	if states[idle] != "deleting" || states[disk] != "deleting" || states[mounted] != "active" || states[held] != "active" {
		t.Fatalf("states %v", states)
	}
	f.stop(container, "stopped")
	if _, err := f.pool.Exec(t.Context(), `update disks set holder_container_id = null where id = $1`, held); err != nil {
		t.Fatal(err)
	}
	if deleted, err := f.storage.DeleteUnfunded(t.Context(), f.ws); err != nil || deleted != 2 {
		t.Fatalf("second pass deleted %d: %v", deleted, err)
	}
}

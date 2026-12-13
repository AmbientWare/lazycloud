package api_test

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type storedSnapshot struct {
	workspace identity.WorkspaceID
	release   uuid.UUID
	id        uuid.UUID
}

func (e *env) storedSnapshot(release uuid.UUID, automatic bool, state apitypes.MemorySnapshotState) storedSnapshot {
	e.t.Helper()
	s := storedSnapshot{release: release}
	available := state == apitypes.MemorySnapshotStateAvailable
	var workspace uuid.UUID
	if err := e.pool.QueryRow(e.t.Context(), `
insert into memory_snapshots (workspace_id, release_id, automatic, state, size_bytes, sha256, finished_at)
select a.workspace_id, r.id, $2, $3,
       case when $4 then 4 end, case when $4 then $5 end, case when $3 <> 'pending' then now() end
from releases r join workloads w on w.id = r.workload_id join apps a on a.id = w.app_id where r.id = $1
returning workspace_id, id`, release, automatic, string(state), available, strings.Repeat("a", 64)).Scan(&workspace, &s.id); err != nil {
		e.t.Fatal(err)
	}
	s.workspace = identity.WorkspaceID(workspace)
	url, err := e.storage.SnapshotUploadURL(e.t.Context(), s.workspace, s.id)
	if err != nil {
		e.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPut, url, bytes.NewReader([]byte("tar!")))
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		e.t.Fatalf("upload the snapshot archive: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	return s
}

func (e *env) snapshotArchiveStatus(s storedSnapshot) int {
	e.t.Helper()
	url, err := e.storage.SnapshotDownloadURL(e.t.Context(), s.workspace, s.id)
	if err != nil {
		e.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodGet, url, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (e *env) restoringContainer(s storedSnapshot, state, purpose string, explicit bool) {
	e.t.Helper()
	dbtest.Exec(e.t, e.pool, `
with host as (insert into hosts (name, token_hash, state, cpu_millis, memory_bytes)
              select 'h-' || gen_random_uuid(), sha256(gen_random_uuid()::text::bytea), 'online', 4000, 1 << 32
              where $3 <> 'pending' returning id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, purpose, snapshot_id)
select a.workspace_id, r.id, r.workload_id, $3, (select id from host), 1, 1000, 1 << 28, $4, case when $5 then $2::uuid end
from releases r join workloads w on w.id = r.workload_id join apps a on a.id = w.app_id where r.id = $1`, s.release, s.id, state, purpose, explicit)
}

func TestDeletingAWorkloadOrAppDeletesItsMemorySnapshotsOnceNoneRestores(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const function = "/workloads/function/summarize_sales"
	deployed := map[string]uuid.UUID{}
	for _, app := range []string{"reports", "ledger", "tools", "kept"} {
		deployed[app] = e.deployApp(app).Releases[0].Id
	}
	for _, path := range []string{"/apps/reports" + function, "/apps/ledger", "/apps/tools" + function} {
		if status := e.do("DELETE", "/v1/workspaces/acme"+path, e.owner, nil, nil); status >= 300 {
			t.Fatalf("delete %s: %d", path, status)
		}
	}
	ofDeletedWorkload := e.storedSnapshot(deployed["reports"], false, apitypes.MemorySnapshotStateAvailable)
	ofDeletedApp := e.storedSnapshot(deployed["ledger"], true, apitypes.MemorySnapshotStateFailed)
	restoring := e.storedSnapshot(deployed["tools"], false, apitypes.MemorySnapshotStateAvailable)
	e.restoringContainer(restoring, "starting", "instance", true)
	live := e.storedSnapshot(deployed["kept"], false, apitypes.MemorySnapshotStateAvailable)

	if _, err := e.execution.DeleteSnapshotsOfDeletedWorkloads(t.Context(), e.storage.DeleteSnapshot); err != nil {
		t.Fatal(err)
	}
	for name, row := range map[string]struct {
		snapshot storedSnapshot
		kept     bool
	}{
		"of a deleted workload":                        {ofDeletedWorkload, false},
		"of a deleted app":                             {ofDeletedApp, false},
		"of a deleted workload a sandbox is restoring": {restoring, true},
		"of a live workload":                           {live, true},
	} {
		want := http.StatusNotFound
		if row.kept {
			want = http.StatusOK
		}
		if status := e.snapshotArchiveStatus(row.snapshot); status != want {
			t.Errorf("the archive of a snapshot %s answers %d, want %d", name, status, want)
		}
		if exists := dbtest.One[bool](t, e.pool, "select exists (select 1 from memory_snapshots where id = $1)", row.snapshot.id); exists != row.kept {
			t.Errorf("a snapshot %s: row kept %v, want %v", name, exists, row.kept)
		}
	}
}

func TestDeletingAMemorySnapshotRemovesItsArchive(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	release := e.deploy().Releases[0].Id
	snapshot := e.storedSnapshot(release, false, apitypes.MemorySnapshotStateAvailable)
	e.restoringContainer(snapshot, "ready", "instance", true)
	path := "/v1/workspaces/acme/memory-snapshots/" + snapshot.id.String()

	if status := e.do("DELETE", path, e.owner, nil, nil); status != http.StatusNoContent {
		t.Fatalf("delete a snapshot a running sandbox started from: %d, want 204", status)
	}
	if status := e.snapshotArchiveStatus(snapshot); status != http.StatusNotFound {
		t.Errorf("the deleted snapshot's archive answers %d, want it gone", status)
	}
	var apiErr apitypes.Error
	if status := e.do("POST", "/v1/workspaces/acme/instances", e.owner, map[string]any{"snapshot_id": snapshot.id}, &apiErr); status != http.StatusNotFound {
		t.Errorf("restore the deleted snapshot: %d %+v, want not found", status, apiErr)
	}
	if status := e.do("DELETE", path, e.owner, nil, &apiErr); status != http.StatusNotFound {
		t.Errorf("delete it again: %d %+v, want not found", status, apiErr)
	}
}

func TestAMemorySnapshotIsKeptWhileInUseOrOutOfReach(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	release := e.deploy().Releases[0].Id
	if _, err := e.identity.CreateWorkspace(t.Context(), "other", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	for name, row := range map[string]struct {
		automatic bool
		state     apitypes.MemorySnapshotState
		restoring func(storedSnapshot)
		workspace string
		want      int
	}{
		"a host is still taking it": {state: apitypes.MemorySnapshotStatePending, want: http.StatusConflict},
		"a sandbox restoring it waits for a host": {
			state: apitypes.MemorySnapshotStateAvailable, want: http.StatusConflict,
			restoring: func(s storedSnapshot) { e.restoringContainer(s, "pending", "instance", true) },
		},
		"a container of its release is starting from it": {
			automatic: true, state: apitypes.MemorySnapshotStateAvailable, want: http.StatusConflict,
			restoring: func(s storedSnapshot) { e.restoringContainer(s, "starting", "serve", false) },
		},
		"another workspace asks": {state: apitypes.MemorySnapshotStateFailed, workspace: "other", want: http.StatusNotFound},
	} {
		snapshot := e.storedSnapshot(release, row.automatic, row.state)
		if row.restoring != nil {
			row.restoring(snapshot)
		}
		workspace := "acme"
		if row.workspace != "" {
			workspace = row.workspace
		}
		var apiErr apitypes.Error
		if status := e.do("DELETE", "/v1/workspaces/"+workspace+"/memory-snapshots/"+snapshot.id.String(), e.owner, nil, &apiErr); status != row.want {
			t.Errorf("%s: %d %+v, want %d", name, status, apiErr, row.want)
		}
		if status := e.snapshotArchiveStatus(snapshot); status != http.StatusOK {
			t.Errorf("%s: the archive answers %d, want it kept", name, status)
		}
		if kept := dbtest.One[bool](t, e.pool, "select exists (select 1 from memory_snapshots where id = $1)", snapshot.id); !kept {
			t.Errorf("%s: the snapshot is gone, want it kept", name)
		}
	}
}

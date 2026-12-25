package api_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func TestASystemAppIsUnreachableThroughUserPaths(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	if status := e.do("PUT", "/v1/workspaces/acme/secrets/ORDERS_PASSWORD", e.owner, apitypes.SecretValueUpdate{Value: "v"}, nil); status != 200 {
		t.Fatalf("set secret: %d", status)
	}
	workspace := identity.WorkspaceID(dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'"))
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindPod, Name: "orders", Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
		Resources:       apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		KeepWarmSeconds: new(-1), Secrets: &[]string{"ORDERS_PASSWORD"},
		Pod: &apitypes.PodSpec{
			Kind: apitypes.PodKindDatabase, Command: &[]string{"postgres"}, Ports: &map[string]int{"postgres": 5432},
			Database: &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: "small", Durable: true},
		},
	}
	var deployed control.DatabaseRelease
	if err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) (err error) {
		deployed, err = control.DeployDatabase(t.Context(), tx, workspace, spec)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	container := dbtest.One[uuid.UUID](t, e.pool, `
with host as (insert into hosts (name, token_hash, state, cpu_millis, memory_bytes)
              values ('db', sha256('db'), 'online', 4000, 1 << 32) returning id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select $1, $2, $3, 'ready', host.id, 1, 1000, 1 << 28 from host returning id`,
		uuid.UUID(workspace), deployed.Release.Id, uuid.UUID(deployed.Workload))
	appID := dbtest.One[uuid.UUID](t, e.pool, "select id from apps where system")

	userSpec := spec
	userSpec.Pod = &apitypes.PodSpec{Kind: apitypes.PodKindPod, Command: spec.Pod.Command}
	userSpec.Source = apitypes.SourceRef{Sha256: deployed.Release.Spec.Source.Sha256}
	app, workload := "/v1/workspaces/acme/apps/db", "/v1/workspaces/acme/apps/db/workloads/pod/orders"
	ctr := "/v1/workspaces/acme/containers/" + container.String()
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{"POST", app + "/deployments", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{userSpec}}},
		{"POST", app + "/releases", userSpec},
		{"GET", app, nil},
		{"PATCH", app, apitypes.AppUpdate{Paused: true}},
		{"DELETE", app, nil},
		{"DELETE", "/v1/workspaces/acme/apps/" + appID.String(), nil},
		{"GET", workload, nil},
		{"POST", workload + "/stop", nil},
		{"POST", workload + "/start", nil},
		{"POST", workload + "/scale", map[string]int{"containers": 2}},
		{"DELETE", workload, nil},
		{"GET", workload + "/versions", nil},
		{"GET", workload + "/logs", nil},
		{"GET", workload + "/output", nil},
		{"POST", ctr + "/stop", nil},
		{"POST", ctr + "/processes", apitypes.ProcessRequest{Args: []string{"psql"}}},
		{"GET", ctr + "/files?path=/", nil},
		{"POST", ctr + "/ports", apitypes.ExposePortRequest{Port: 5432}},
		{"PUT", ctr + "/network", map[string]any{"block_network": false, "allow_list": []string{}}},
		{"PUT", ctr + "/ttl", map[string]any{"ttl": 60}},
		{"POST", ctr + "/snapshots", nil},
		{"POST", ctr + "/filesystem-images", nil},
		{"POST", ctr + "/connect", nil},
		{"GET", ctr + "/output", nil},
	} {
		var refused apitypes.Error
		if status := e.do(call.method, call.path, e.owner, call.body, &refused); status != http.StatusConflict || refused.Code != apitypes.Conflict {
			t.Errorf("%s %s: %d %+v, want a conflict", call.method, call.path, status, refused)
		}
	}
	var instance apitypes.Error
	if status := e.do("POST", "/v1/workspaces/acme/instances", e.owner, map[string]any{"release_id": deployed.Release.Id}, &instance); status != http.StatusNotFound {
		t.Errorf("instance of the database release: %d %+v, want not found", status, instance)
	}

	var apps apitypes.AppPage
	if status := e.do("GET", "/v1/workspaces/acme/apps", e.owner, nil, &apps); status != 200 || len(apps.Apps) != 1 || apps.Apps[0].Name != "reports" {
		t.Errorf("apps: %d %+v, want only reports", status, apps)
	}
	var workloads apitypes.WorkloadPage
	if status := e.do("GET", "/v1/workspaces/acme/workloads", e.owner, nil, &workloads); status != 200 || len(workloads.Workloads) != 1 || workloads.Workloads[0].App != "reports" {
		t.Errorf("workloads: %d %+v, want only the one of reports", status, workloads)
	}
	for _, query := range []string{"", "?live=true", "?workload_id=" + uuid.UUID(deployed.Workload).String()} {
		var containers apitypes.ContainerPage
		if status := e.do("GET", "/v1/workspaces/acme/containers"+query, e.owner, nil, &containers); status != 200 || len(containers.Containers) != 0 {
			t.Errorf("containers%s: %d %+v, want none", query, status, containers)
		}
	}
	var secret apitypes.Secret
	if status := e.do("GET", "/v1/workspaces/acme/secrets/ORDERS_PASSWORD", e.owner, nil, &secret); status != 200 || len(secret.UsedBy) != 0 {
		t.Errorf("secret: %d %+v, want no users", status, secret)
	}

	id := execution.ContainerID(container)
	if _, err := e.execution.CreateSnapshot(t.Context(), execution.CallerDatabases, workspace, id, nil); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Errorf("snapshot of a database container by its owner: %v, want it refused as not checkpointable", err)
	}
	if _, err := e.execution.StopContainer(t.Context(), execution.CallerUser, workspace, id); !errors.Is(err, execution.ErrSystemContainer) {
		t.Errorf("stop by a user caller: %v, want %v", err, execution.ErrSystemContainer)
	}
	stopped, err := e.execution.StopContainer(t.Context(), execution.CallerDatabases, workspace, id)
	if err != nil || stopped.State == execution.ContainerReady {
		t.Errorf("stop by the databases owner: %+v %v, want the container stopping", stopped.State, err)
	}
	c := control.NewControl(e.pool)
	if _, err := c.StopWorkload(t.Context(), execution.CallerUser, workspace, deployed.Workload); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Errorf("stop of the database workload by a user caller: %v, want a conflict", err)
	}
	if w, err := c.StopWorkload(t.Context(), execution.CallerDatabases, workspace, deployed.Workload); err != nil || w.State != apitypes.WorkloadStateStopped {
		t.Errorf("stop of the database workload by the databases owner: %+v %v, want stopped", w, err)
	}
}

func TestADatabaseIsNotDeployedIntoAUserApp(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deployApp(control.DatabaseApp)
	workspace := identity.WorkspaceID(dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'"))
	err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		_, err := control.DeployDatabase(t.Context(), tx, workspace, apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindPod, Name: "orders", Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
			Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
			Pod: &apitypes.PodSpec{
				Kind: apitypes.PodKindDatabase, Command: &[]string{"postgres"},
				Database: &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: "small", Durable: true},
			},
		})
		return err
	})
	var refused *apitypes.Error
	if !errors.As(err, &refused) || refused.Code != apitypes.Conflict {
		t.Fatalf("deploy database: %v, want a conflict", err)
	}
	var app apitypes.App
	if status := e.do("GET", "/v1/workspaces/acme/apps/"+control.DatabaseApp, e.owner, nil, &app); status != 200 {
		t.Fatalf("the user's app: %d", status)
	}
}

func TestAUserDeployCannotDescribeADatabaseEngine(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	deployed := e.deploy()
	engine := &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: "small", Durable: true}
	for _, c := range []struct {
		name string
		pod  apitypes.PodSpec
	}{
		{"a pod of kind database", apitypes.PodSpec{Kind: apitypes.PodKindDatabase, Command: &[]string{"postgres"}, Database: engine}},
		{"a pod of kind database without its engine", apitypes.PodSpec{Kind: apitypes.PodKindDatabase, Command: &[]string{"postgres"}}},
		{"a pod carrying a database's engine", apitypes.PodSpec{Kind: apitypes.PodKindPod, Command: &[]string{"postgres"}, Database: engine}},
	} {
		spec := apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindPod, Name: "orders", Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
			Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512}, Source: deployed.Releases[0].Spec.Source, Pod: &c.pod,
		}
		for _, path := range []string{
			"/v1/workspaces/acme/apps/reports/deployments", "/v1/workspaces/acme/apps/reports/releases", "/v1/workspaces/acme/apps/reports/previews",
		} {
			var body any = spec
			switch {
			case strings.HasSuffix(path, "deployments"):
				body = apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}
			case strings.HasSuffix(path, "previews"):
				body = apitypes.PreviewRequest{Spec: spec}
			}
			var refused apitypes.Error
			if status := e.do("POST", path, e.owner, body, &refused); status != http.StatusBadRequest || refused.Code != apitypes.InvalidRequest {
				t.Errorf("%s to %s: %d %+v, want it refused as invalid", c.name, path, status, refused)
			}
		}
	}
	var workloads apitypes.WorkloadPage
	if status := e.do("GET", "/v1/workspaces/acme/workloads", e.owner, nil, &workloads); status != 200 || len(workloads.Workloads) != len(deployed.Releases) {
		t.Errorf("workloads: %d %+v, want only those deployed before", status, workloads)
	}
}

func TestADatabaseMountsNoVolumesOrDisks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	workspace := identity.WorkspaceID(dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'"))
	for _, c := range []struct {
		name    string
		volumes *[]apitypes.VolumeMountSpec
		disks   *[]apitypes.DiskMountSpec
	}{
		{name: "a volume", volumes: &[]apitypes.VolumeMountSpec{{Name: "data"}}},
		{name: "a disk", disks: &[]apitypes.DiskMountSpec{{Name: "scratch", MountPath: "/scratch", SizeBytes: 1 << 30}}},
	} {
		err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
			_, err := control.DeployDatabase(t.Context(), tx, workspace, apitypes.WorkloadSpec{
				Kind: apitypes.WorkloadKindPod, Name: "orders", Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
				Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512}, Volumes: c.volumes, Disks: c.disks,
				Pod: &apitypes.PodSpec{
					Kind: apitypes.PodKindDatabase, Command: &[]string{"postgres"},
					Database: &apitypes.PodDatabase{Engine: apitypes.Postgres, Size: "small", Durable: true},
				},
			})
			return err
		})
		if apitypes.CodeOf(err) != apitypes.InvalidRequest {
			t.Errorf("a database deployed with %s: %v, want it refused as invalid", c.name, err)
		}
	}
}

func TestADatabaseSecretIsReadableAndRefusesUserWrites(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	workspace := identity.WorkspaceID(dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'"))
	const name = "LAZYCLOUD_DB_ORDERS_PASSWORD"
	if err := pgx.BeginFunc(t.Context(), e.pool, func(tx pgx.Tx) error {
		return e.secrets.SetDatabaseSecret(t.Context(), tx, workspace, name, "issued")
	}); err != nil {
		t.Fatal(err)
	}
	path := "/v1/workspaces/acme/secrets/" + name
	for _, write := range []struct{ method, precondition string }{
		{"PUT", ""}, {"PUT", "If-Match"}, {"PUT", "If-None-Match"}, {"DELETE", ""},
	} {
		header := http.Header{}
		if write.precondition != "" {
			header.Set(write.precondition, "*")
		}
		var body any
		if write.method == "PUT" {
			body = apitypes.SecretValueUpdate{Value: "changed"}
		}
		resp, err := e.send(write.method, path, e.owner, body, header)
		if err != nil {
			t.Fatal(err)
		}
		var failure apitypes.Error
		err = json.NewDecoder(resp.Body).Decode(&failure)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusConflict || failure.Code != apitypes.Conflict {
			t.Fatalf("%s %s: %d %+v %v", write.method, write.precondition, resp.StatusCode, failure, err)
		}
	}
	var revealed apitypes.SecretValue
	if status := e.do("GET", path+"/value", e.owner, nil, &revealed); status != http.StatusOK || revealed.Value != "issued" {
		t.Fatalf("reveal after refused writes: %d %q", status, revealed.Value)
	}
}

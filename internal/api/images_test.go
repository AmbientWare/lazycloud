package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

func TestDeployPinsTheImageReference(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	first := "registry.example.com/lazycloud/images@sha256:" + strings.Repeat("1", 64)
	if _, err := e.pool.Exec(ctx, `
with ws as (select id from workspaces where name = 'acme'),
     src as (insert into source_objects (workspace_id, sha256, size_bytes) select id, sha256('src'), 1 from ws),
     img as (insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at)
             values (sha256('image'), 'img_000000000000000000000001', 'FROM x', '3.12', 'amd64', $1, now()) returning digest)
insert into workspace_images (workspace_id, image_digest) select ws.id, img.digest from ws, img`, first); err != nil {
		t.Fatal(err)
	}
	converted := func(reference string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `
with layer as (
    insert into image_layers (id, blob_digest, diff_id, frames)
    values (gen_random_uuid(), 'sha256:' || encode(sha256($1::text::bytea), 'hex'), 'sha256:' || encode(sha256($1::text::bytea), 'hex'), 0)
    returning id
)
insert into image_reference_layers (reference, position, layer_id) select $1, 0, id from layer`, reference); err != nil {
			t.Fatal(err)
		}
	}
	converted(first)
	var source string
	if err := e.pool.QueryRow(ctx, "select encode(sha256('src'), 'hex')").Scan(&source); err != nil {
		t.Fatal(err)
	}
	imageID := "img_000000000000000000000001"
	forged := "docker.io/attacker/image@sha256:" + strings.Repeat("f", 64)
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindFunction, Name: "summarize_sales", Runtime: new(apitypes.Python), Handler: new("reports:summarize_sales"), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: new(apitypes.N312), ImageId: &imageID, Reference: &forged},
		Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
	}
	var apiErr apitypes.Error
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner,
		apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, &apiErr); status != 400 {
		t.Fatalf("a caller cannot choose the reference: %d %+v", status, apiErr)
	}
	spec.Image.Reference = nil
	deploy := func() apitypes.Release {
		t.Helper()
		var d apitypes.Deployment
		if status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner,
			apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, &d); status != 200 || len(d.Releases) != 1 {
			t.Fatalf("deploy: %d %+v", status, d)
		}
		return d.Releases[0]
	}
	v1 := deploy()
	if r := v1.Spec.Image.Reference; r == nil || *r != first {
		t.Fatalf("the release pins the workspace's image, got %v", r)
	}
	second := "registry.example.com/lazycloud/images@sha256:" + strings.Repeat("2", 64)
	converted(second)
	if _, err := e.pool.Exec(ctx, "update images set reference = $1", second); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := e.pool.QueryRow(ctx, "select spec -> 'image' ->> 'reference' from releases where id = $1", v1.Id).Scan(&stored); err != nil || stored != first {
		t.Fatalf("a published rebuild leaves the release alone: %q %v", stored, err)
	}
	if v2 := deploy(); v2.Version == nil || *v2.Version != 2 || *v2.Spec.Image.Reference != second {
		t.Fatalf("redeploying picks up the new image as a new release: %+v", v2)
	}
}

func TestAMemberListsAndDeletesAnImageOnceNothingDeploysIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	const imageID = "img_000000000000000000000002"
	reference := "registry.example.com/lazycloud/images@sha256:" + strings.Repeat("3", 64)
	if _, err := e.pool.Exec(ctx, `
with ws as (select id from workspaces where name = 'acme'),
     src as (insert into source_objects (workspace_id, sha256, size_bytes) select id, sha256('src'), 1 from ws),
     img as (insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at)
             values (sha256('image'), $1, 'FROM x', '3.12', 'amd64', $2, now()) returning digest),
     held as (insert into workspace_images (workspace_id, image_digest) select ws.id, img.digest from ws, img),
     layer as (insert into image_layers (id, blob_digest, diff_id, frames)
               values (gen_random_uuid(), 'sha256:' || encode(sha256('l'), 'hex'), 'sha256:' || encode(sha256('l'), 'hex'), 0) returning id)
insert into image_reference_layers (reference, position, layer_id) select $2, 0, id from layer`, imageID, reference); err != nil {
		t.Fatal(err)
	}
	viewer := e.token("viewer@example.com", false)
	var me apitypes.Me
	if status := e.do("GET", "/v1/me", viewer, nil, &me); status != 200 {
		t.Fatalf("me: %d", status)
	}
	if _, err := e.pool.Exec(ctx, `insert into workspace_members (workspace_id, user_id, role)
		select id, $1, 'member' from workspaces where name = 'acme'`, me.User.Id); err != nil {
		t.Fatal(err)
	}
	var m apitypes.Member
	if status := e.do("PATCH", "/v1/workspaces/acme/members/"+me.User.Id.String(), e.owner,
		apitypes.MemberRoleRequest{Role: apitypes.InvitationRoleViewer}, &m); status != 200 {
		t.Fatalf("make viewer: %d", status)
	}

	const list, one = "/v1/workspaces/acme/images", "/v1/workspaces/acme/images/" + imageID
	var page apitypes.ImagePage
	if status := e.do("GET", list, e.owner, nil, &page); status != 200 || len(page.Images) != 1 || page.NextCursor != nil {
		t.Fatalf("list: %d %+v", status, page)
	}
	if got := page.Images[0]; got.Id != imageID || got.Kind != apitypes.Built || !got.Ready {
		t.Fatalf("the listed image: %+v", got)
	}
	var apiErr apitypes.Error
	for who, token := range map[string]string{"a viewer": viewer, "another account": e.outsider} {
		for _, call := range [][2]string{{"GET", list}, {"DELETE", one}} {
			if status := e.do(call[0], call[1], token, nil, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
				t.Fatalf("%s %s as %s: %d %+v", call[0], call[1], who, status, apiErr)
			}
		}
	}

	var source string
	if err := e.pool.QueryRow(ctx, "select encode(sha256('src'), 'hex')").Scan(&source); err != nil {
		t.Fatal(err)
	}
	id := imageID
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindFunction, Name: "summarize_sales", Runtime: new(apitypes.Python), Handler: new("reports:summarize_sales"), Source: apitypes.SourceRef{Sha256: source},
		Image:     apitypes.ImageSpec{PythonVersion: new(apitypes.N312), ImageId: &id},
		Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
	}
	var d apitypes.Deployment
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner,
		apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, &d); status != 200 {
		t.Fatalf("deploy: %d", status)
	}
	if status := e.do("DELETE", one, e.owner, nil, &apiErr); status != 409 || apiErr.Code != apitypes.Conflict {
		t.Fatalf("deleting a deployed image: %d %+v", status, apiErr)
	}
	var deleted apitypes.Workload
	if status := e.do("DELETE", "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales", e.owner, nil, &deleted); status != 200 {
		t.Fatalf("delete the function: %d", status)
	}
	if status := e.do("DELETE", one, e.owner, nil, nil); status != 204 {
		t.Fatalf("delete: %d", status)
	}
	for _, method := range []string{"GET", "DELETE"} {
		if status := e.do(method, one, e.owner, nil, &apiErr); status != 404 || apiErr.Code != apitypes.NotFound {
			t.Fatalf("%s a deleted image: %d %+v", method, status, apiErr)
		}
	}
	if status := e.do("GET", list, e.owner, nil, &page); status != 200 || len(page.Images) != 0 {
		t.Fatalf("list after the delete: %d %+v", status, page)
	}
}

func TestAContainerGrantsOnlyTheSecretsItsWorkloadLists(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	source := e.deploy().Releases[0].Spec.Source
	const imageID = "img_000000000000000000000003"
	reference := "registry.example.com/lazycloud/images@sha256:" + strings.Repeat("4", 64)
	dbtest.Exec(t, e.pool, `
with ws as (select id from workspaces where name = 'acme'),
     img as (insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at, build_secrets)
             values (sha256('image'), $1, 'FROM x', '3.12', 'amd64', $2, now(), '{"HF_TOKEN": "v1"}') returning digest),
     held as (insert into workspace_images (workspace_id, image_digest) select ws.id, img.digest from ws, img),
     layer as (insert into image_layers (id, blob_digest, diff_id, frames)
               values (gen_random_uuid(), 'sha256:' || encode(sha256('l'), 'hex'), 'sha256:' || encode(sha256('l'), 'hex'), 0) returning id)
insert into image_reference_layers (reference, position, layer_id) select $2, 0, id from layer`, imageID, reference)
	workspace := dbtest.One[uuid.UUID](t, e.pool, "select id from workspaces where name = 'acme'")
	for _, name := range []string{"HF_TOKEN", "STORE_KEY", "STORE_SECRET"} {
		if _, err := e.secrets.Set(t.Context(), identity.WorkspaceID(workspace), name, "value"); err != nil {
			t.Fatal(err)
		}
	}
	host := dbtest.NewHost(t, e.pool, 4000, 1<<32)
	running := func(release uuid.UUID) uuid.UUID {
		return dbtest.One[uuid.UUID](t, e.pool, `
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select $1, r.id, r.workload_id, 'ready', $2, 1, 1000, 1 << 28 from releases r where r.id = $3
returning id`, workspace, host, release)
	}
	container := running(dbtest.One[uuid.UUID](t, e.pool, "select id from releases limit 1"))

	id := imageID
	spec := func(name string, image *string, volumes ...apitypes.VolumeMountSpec) apitypes.WorkloadSpec {
		return apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindFunction, Name: name, Runtime: new(apitypes.Python), Handler: new("reports:" + name), Source: source,
			Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312), ImageId: image}, Volumes: new(append([]apitypes.VolumeMountSpec{}, volumes...)),
			Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		}
	}
	bucket := apitypes.VolumeMountSpec{Name: "data", CloudBucket: &apitypes.CloudBucketSpec{
		Bucket: "my-data", Region: new("us-east-2"), AccessKeySecret: "STORE_KEY", SecretKeySecret: "STORE_SECRET",
	}}
	secret := spec("box", nil)
	secret.Kind, secret.Runtime, secret.Handler, secret.Secrets = apitypes.WorkloadKindPod, nil, nil, &[]string{"HF_TOKEN"}
	secret.Pod = &apitypes.PodSpec{Kind: apitypes.PodKindPod, Command: &[]string{"sleep", "infinity"}}
	keyed := spec("keyed", nil)
	keyed.Secrets = &[]string{"HF_TOKEN"}
	var pod apitypes.Deployment
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports/deployments", e.owner,
		apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{secret, keyed, spec("own", &id, bucket)}}, &pod); status != 200 || len(pod.Releases) != 3 || pod.Releases[0].Name != "box" {
		t.Fatalf("deploy a pod, a function with a secret and one of the built image and the bucket: %d %+v", status, pod)
	}
	own, err := e.execution.ContainerPrincipal(t.Context(), compute.HostID(host), execution.ContainerID(running(pod.Releases[2].Id)), nil)
	if err != nil {
		t.Fatal(err)
	}
	pickled := apitypes.TaskInput{Encoding: apitypes.TaskInputEncodingCloudpickle, Data: &[]byte{0x80, 0x05, 0x4e, 0x2e}}
	plain := apitypes.TaskInput{Encoding: apitypes.TaskInputEncodingJson, Value: new(json.RawMessage(`{"args": [], "kwargs": {}}`))}
	const keyedPath = "/v1/workspaces/acme/apps/reports/workloads/function/keyed"
	var ran apitypes.SubmitTasksResponse
	if status := e.do("POST", keyedPath+"/tasks", e.owner, apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{pickled}}, &ran); status != 201 {
		t.Fatalf("a member submits pickled input: %d %+v", status, ran)
	}
	held := spec("held", nil)
	held.Secrets = &[]string{"HF_TOKEN"}
	var preview apitypes.Preview
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports/previews", e.owner, apitypes.PreviewRequest{Spec: held}, &preview); status != 201 {
		t.Fatalf("preview a function with a secret: %d %+v", status, preview)
	}

	asJSON := func(v any) []byte {
		body, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	const deployments, releases = "/v1/workspaces/acme/apps/reports/deployments", "/v1/workspaces/acme/apps/reports/releases"
	for _, c := range []struct {
		name  string
		lists []string
		self  bool
		path  string
		body  []byte
		want  int
	}{
		{"a deploy of an image built with a secret it does not list", nil, false,
			deployments, asJSON(apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec("built", &id)}}), http.StatusForbidden},
		{"a release of an image built with a secret it does not list", nil, false,
			releases, asJSON(spec("built", &id)), http.StatusForbidden},
		{"a deploy whose cloud bucket keys it does not list", nil, false,
			deployments, asJSON(apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec("mounted", nil, bucket)}}), http.StatusForbidden},
		{"an instance with its own command of a release with a secret it does not list", nil, false,
			"/v1/workspaces/acme/instances", asJSON(apitypes.CreateInstanceRequest{ReleaseId: &pod.Releases[0].Id, Command: &[]string{"env"}}), http.StatusForbidden},
		{"files written into a preview with a secret it does not list", nil, false,
			"/v1/workspaces/acme/previews/" + preview.Id.String() + "/files", make([]byte, 1024), http.StatusForbidden},
		{"pickled input to a function with a secret it does not list", nil, false,
			keyedPath + "/tasks", asJSON(apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{plain, pickled}}), http.StatusForbidden},
		{"a pickled run of a function with a secret it does not list", nil, false,
			keyedPath + "/run", asJSON(apitypes.RunTaskRequest{Input: pickled}), http.StatusForbidden},
		{"a rerun of pickled input on a function with a secret it does not list", nil, false,
			"/v1/workspaces/acme/tasks/" + ran.Tasks[0].Id.String() + "/rerun", nil, http.StatusForbidden},
		{"JSON input to a function with a secret it does not list", nil, false,
			keyedPath + "/tasks", asJSON(apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{plain}}), http.StatusCreated},
		{"pickled input to a function whose secrets it lists", []string{"HF_TOKEN"}, false,
			keyedPath + "/tasks", asJSON(apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{pickled}}), http.StatusCreated},
		{"pickled input to a function with its own image and bucket, from its own container", nil, true,
			"/v1/workspaces/acme/apps/reports/workloads/function/own/tasks", asJSON(apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{pickled}}), http.StatusCreated},
		{"a deploy of its own image and bucket, from its own container", nil, true,
			deployments, asJSON(apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec("again", &id, bucket)}}), http.StatusOK},
		{"a deploy of only secrets it lists", []string{"HF_TOKEN", "STORE_KEY", "STORE_SECRET"}, false,
			deployments, asJSON(apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec("both", &id, bucket)}}), http.StatusOK},
	} {
		caller := identity.ContainerPrincipal{
			Container: container, Spec: apitypes.WorkloadSpec{Secrets: &c.lists},
			Workspace: identity.Workspace{ID: identity.WorkspaceID(workspace), Name: "acme", State: identity.WorkspaceActive},
		}
		if c.self {
			caller = own
		}
		inside := api.WithContainer(t.Context(), caller)
		req := httptest.NewRequestWithContext(inside, "POST", c.path, bytes.NewReader(c.body))
		req.Header.Set("Content-Type", "application/json")
		if strings.HasSuffix(c.path, "/files") {
			req.Header.Set("Content-Type", "application/octet-stream")
		}
		rec := httptest.NewRecorder()
		e.containerAPI.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, rec.Code, rec.Body, c.want)
		}
	}
}

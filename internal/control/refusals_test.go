package control

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
)

func account(t *testing.T, pool *pgxpool.Pool, ws identity.WorkspaceID, terms string, card bool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
update billing_accounts set complimentary_since = null, terms_version = $2,
       payment_method_attached_at = case when $3 then now() end
where user_id = (select user_id from workspace_members where workspace_id = $1 and role = 'owner')`,
		uuid.UUID(ws), terms, card); err != nil {
		t.Fatal(err)
	}
}

func devbox(name string, sizeBytes int64) apitypes.WorkloadSpec {
	spec := pod(name, apitypes.PodKindDevbox)
	spec.Pod.Ports = nil
	spec.Disks = &[]apitypes.DiskMountSpec{{Name: name, SizeBytes: sizeBytes, MountPath: "/"}}
	return spec
}

func deployRefusals(t *testing.T, c *Control, ws identity.WorkspaceID, specs ...apitypes.WorkloadSpec) []apitypes.DeploymentRefusal {
	t.Helper()
	_, err := c.Deploy(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: specs})
	if err == nil {
		return nil
	}
	var refused *RefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("deploy: %v", err)
	}
	return refused.Refusals
}

func refusedBy(t *testing.T, c *Control, ws identity.WorkspaceID, specs ...apitypes.WorkloadSpec) []string {
	t.Helper()
	var out []string
	for _, r := range deployRefusals(t, c, ws, specs...) {
		out = append(out, r.Name+" "+string(r.Gate)+": "+r.Remedy)
	}
	return out
}

func refusedGates(t *testing.T, c *Control, ws identity.WorkspaceID, specs ...apitypes.WorkloadSpec) []apitypes.DeploymentGate {
	t.Helper()
	var out []apitypes.DeploymentGate
	for _, r := range deployRefusals(t, c, ws, specs...) {
		out = append(out, r.Gate)
	}
	return out
}

func comingSoonGPU(t *testing.T) (soon, offered apitypes.GpuType) {
	t.Helper()
	for _, m := range billing.GPUModels() {
		switch {
		case !m.Enabled && soon == "":
			soon = apitypes.GpuType(m.Type)
		case m.Enabled && offered == "":
			offered = apitypes.GpuType(m.Type)
		}
	}
	if soon == "" || offered == "" {
		t.Fatal("the rate card needs an offered and a coming-soon model")
	}
	return soon, offered
}

func TestDeployCountsEachDiskOnce(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	account(t, pool, ws, "free-v2", true)
	if got := refusedBy(t, c, ws, devbox("box", 10<<30)); !slices.Equal(got, []string{"box disk_allowance: upgrade to Team"}) {
		t.Fatalf("a disk on Free: %v", got)
	}
	if _, err := pool.Exec(t.Context(), "update billing_accounts set complimentary_since = now()"); err != nil {
		t.Fatal(err)
	}
	box := devbox("box", 600<<30)
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("complimentary: %v", got)
	}
	account(t, pool, ws, "team-v3", true)
	if _, err := pool.Exec(t.Context(), "insert into disks (workspace_id, name, size_bytes) values ($1, 'box', $2)", uuid.UUID(ws), int64(600<<30)); err != nil {
		t.Fatal(err)
	}
	box.Environment = &map[string]string{"CHANGED": "1"}
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("redeploy of a 600 GiB disk on Team's 1024: %v", got)
	}
	second := devbox("other", 600<<30)
	if got := refusedBy(t, c, ws, box, second); !slices.Equal(got, []string{"other disk_allowance: delete disks it no longer needs or declare smaller ones"}) {
		t.Fatalf("a second 600 GiB disk: %v", got)
	}
}

func TestDeployRefusesWhatThePlanCannotRun(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	pinned := function("pinned")
	pinned.Placement = &apitypes.Placement{Region: new(apitypes.UsEast)}
	model := function("model")
	model.Resources.Gpu = &[]apitypes.GpuType{apitypes.L40S}
	cards := function("cards")
	cards.Resources.Gpu, cards.Resources.GpuCount = &[]apitypes.GpuType{apitypes.L4}, new(2)
	warm := function("warm")
	warm.Autoscaler = &apitypes.Autoscaler{MinContainers: new(11), MaxContainers: new(11)}
	warmGPU := function("warmgpu")
	warmGPU.Resources.Gpu = &[]apitypes.GpuType{apitypes.L4}
	warmGPU.Autoscaler = &apitypes.Autoscaler{MinContainers: new(2), MaxContainers: new(2)}
	specs := []apitypes.WorkloadSpec{pinned, model, cards, warm, warmGPU}

	account(t, pool, ws, "free-v2", false)
	want := []string{
		"cards gpu_count: add a payment method",
		"model gpu_model: add a payment method",
		"pinned region_selection: upgrade to Team",
		"warm warm_floor: add a payment method",
		"warmgpu warm_floor: add a payment method",
	}
	if got := refusedBy(t, c, ws, specs...); !slices.Equal(got, want) {
		t.Fatalf("Free without a card refused\n%v\nwant\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var apps int
	if err := pool.QueryRow(t.Context(), "select count(*) from apps").Scan(&apps); err != nil || apps != 0 {
		t.Fatalf("a refused deploy left %d apps, %v", apps, err)
	}
	account(t, pool, ws, "free-v2", true)
	cards.Resources.GpuCount = new(6)
	if got := refusedBy(t, c, ws, cards); !slices.Equal(got, []string{"cards gpu_count: upgrade to Team"}) {
		t.Fatalf("6 GPUs on Free: %v", got)
	}
	if _, err := pool.Exec(t.Context(), "update billing_accounts set complimentary_since = now()"); err != nil {
		t.Fatal(err)
	}
	if got := refusedBy(t, c, ws, specs...); got != nil {
		t.Fatalf("complimentary refused %v", got)
	}

	if _, err := pool.Exec(t.Context(), `insert into secrets (workspace_id, name, key_id, wrapped_key, nonce, ciphertext)
values ($1, 'HAVE', 'k', '\x00', '\x000000000000000000000000', '\x00')`, uuid.UUID(ws)); err != nil {
		t.Fatal(err)
	}
	keyed := function("keyed")
	keyed.Secrets = &[]string{"HAVE"}
	if got := refusedGates(t, c, ws, keyed); got != nil {
		t.Fatalf("a secret the workspace has: %v", got)
	}
	keyed.Secrets = &[]string{"HAVE", "TOKEN"}
	if got := refusedGates(t, c, ws, keyed); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.MissingSecrets}) {
		t.Fatalf("a secret the workspace lacks: %v", got)
	}

	soon, offered := comingSoonGPU(t)
	train := function("train")
	train.Resources.Gpu = &[]apitypes.GpuType{soon}
	if got := refusedGates(t, c, ws, train); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.GpuUnavailable}) {
		t.Fatalf("%s on the fleet: %v", soon, got)
	}
	fallback := train
	fallback.Resources.Gpu = &[]apitypes.GpuType{soon, offered}
	if got := refusedGates(t, c, ws, fallback); got != nil {
		t.Fatalf("%s then %s on the fleet: %v", soon, offered, got)
	}
	joined := train
	joined.Placement = &apitypes.Placement{Machine: new("gpu-1")}
	if got := refusedGates(t, c, ws, joined); got != nil {
		t.Fatalf("%s on a joined machine: %v", soon, got)
	}
	if _, err := pool.Exec(t.Context(), `
with owner as (select user_id from workspace_members where workspace_id = $1 and role = 'owner'),
     conn as (insert into cloud_connections (account_id, aws_account_id, phase) select user_id, '123456789012', 'ready' from owner returning id)
update workspaces set connection_id = (select id from conn) where id = $1`, uuid.UUID(ws)); err != nil {
		t.Fatal(err)
	}
	if got := refusedGates(t, c, ws, train); got != nil {
		t.Fatalf("%s in a connected account: %v", soon, got)
	}
}

func TestDeployRefusesARootDiskSmallerThanItsImage(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	const imageBytes = 10 << 30
	if _, err := pool.Exec(t.Context(), `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture, reference, ready_at)
    values (sha256('image'), 'img_000000000000000000000001', '', '3.12', 'amd64', 'registry/repo@sha256:1', now())
    returning digest
), ws as (insert into workspace_images (workspace_id, image_digest) select $1, digest from image),
layer as (
    insert into image_layers (id, blob_digest, diff_id, frames)
    values (gen_random_uuid(), 'sha256:' || repeat('a', 64), 'sha256:' || repeat('b', 64), $2)
    returning id
)
insert into image_reference_layers (reference, position, layer_id) select 'registry/repo@sha256:1', 0, id from layer`, uuid.UUID(ws), imageBytes/imagefs.FrameSize); err != nil {
		t.Fatal(err)
	}
	box := devbox("box", imageBytes)
	box.Image.ImageId = new("img_000000000000000000000001")
	if got := refusedGates(t, c, ws, box); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.DiskImage}) {
		t.Fatalf("a 10 GiB root for a 10 GiB image: %v", got)
	}
	if _, err := pool.Exec(t.Context(), "insert into disks (workspace_id, name, size_bytes) values ($1, 'box', $2)", uuid.UUID(ws), int64(10<<30)); err != nil {
		t.Fatal(err)
	}
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("a redeploy of a seeded 10 GiB root: %v", got)
	}
	box.Disks = &[]apitypes.DiskMountSpec{{Name: "box", SizeBytes: 12 << 30, MountPath: "/"}}
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("a 12 GiB root: %v", got)
	}

	if got := refusedGates(t, c, ws, devbox("small", 1<<30)); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.DiskMinimum}) {
		t.Fatalf("a 1 GiB devbox root: %v", got)
	}
	work := function("work")
	work.Disks = &[]apitypes.DiskMountSpec{{Name: "work", SizeBytes: 2 << 30, MountPath: "/"}}
	if got := refusedGates(t, c, ws, work); got != nil {
		t.Fatalf("a function's 2 GiB disk at /: %v", got)
	}
}

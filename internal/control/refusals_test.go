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
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/rootdisk"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

func account(t *testing.T, pool *pgxpool.Pool, ws identity.WorkspaceID, terms billing.TermsVersion, card bool) {
	t.Helper()
	dbtest.Exec(t, pool, `
update billing_accounts set complimentary_since = null, terms_version = $2,
       payment_method_attached_at = case when $3 then now() end
where user_id = (select user_id from workspace_members where workspace_id = $1 and role = 'owner')`,
		uuid.UUID(ws), string(terms), card)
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
		out = append(out, r.Name+" "+string(r.Gate))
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

func plan(t *testing.T, id billing.PlanID) billing.Entitlements {
	t.Helper()
	p, err := billing.PlanFor(id)
	if err != nil {
		t.Fatal(err)
	}
	return p.Entitlements
}

func TestDeployCountsEachDiskOnce(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	free, team := plan(t, billing.PlanFree), plan(t, billing.PlanTeam)
	account(t, pool, ws, billing.TermsFree, true)
	overFree := max(int64(free.MaxWorkspaceDiskGiB+1)<<30, rootdisk.MinBytes)
	if got := refusedBy(t, c, ws, devbox("box", overFree)); !slices.Equal(got, []string{"box disk_allowance"}) {
		t.Fatalf("a disk past the Free allowance: %v", got)
	}
	dbtest.Exec(t, pool, "update billing_accounts set complimentary_since = now()")
	half := int64(team.MaxWorkspaceDiskGiB/2+1) << 30
	box := devbox("box", half)
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("complimentary: %v", got)
	}
	account(t, pool, ws, billing.TermsTeam, true)
	dbtest.Exec(t, pool, "insert into disks (workspace_id, name, size_bytes) values ($1, 'box', $2)", uuid.UUID(ws), half)
	box.Environment = &map[string]string{"CHANGED": "1"}
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("redeploy of a disk over half of Team's allowance: %v", got)
	}
	second := devbox("other", half)
	if got := refusedBy(t, c, ws, box, second); !slices.Equal(got, []string{"other disk_allowance"}) {
		t.Fatalf("a second disk over half of Team's allowance: %v", got)
	}
}

func TestDeployRefusesWhatThePlanCannotRun(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	free := plan(t, billing.PlanFree)
	pinned := function("pinned")
	pinned.Placement = &apitypes.Placement{Region: new(apitypes.UsEast)}
	model := function("model")
	model.Resources.Gpu = &[]apitypes.GpuType{apitypes.L40S}
	cards := function("cards")
	cards.Resources.Gpu, cards.Resources.GpuCount = &[]apitypes.GpuType{apitypes.L4}, new(free.MaxGPUs+1)
	warm := function("warm")
	warm.Autoscaler = &apitypes.Autoscaler{MinContainers: new(free.MaxCPUContainers + 1), MaxContainers: new(free.MaxCPUContainers + 1)}
	warmGPU := function("warmgpu")
	warmGPU.Resources.Gpu = &[]apitypes.GpuType{apitypes.L4}
	warmGPU.Autoscaler = &apitypes.Autoscaler{MinContainers: new(free.MaxGPUs + 1), MaxContainers: new(free.MaxGPUs + 1)}
	specs := []apitypes.WorkloadSpec{pinned, model, cards, warm, warmGPU}

	account(t, pool, ws, billing.TermsFree, false)
	want := []string{"cards gpu_count", "model gpu_model", "pinned region_selection", "warm warm_floor", "warmgpu warm_floor"}
	if got := refusedBy(t, c, ws, specs...); !slices.Equal(got, want) {
		t.Fatalf("Free without a card refused\n%v\nwant\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if apps := dbtest.One[int](t, pool, "select count(*) from apps"); apps != 0 {
		t.Fatalf("a refused deploy left %d apps", apps)
	}
	account(t, pool, ws, billing.TermsFree, true)
	want = slices.DeleteFunc(want, func(s string) bool { return s == "model gpu_model" })
	if got := refusedBy(t, c, ws, specs...); !slices.Equal(got, want) {
		t.Fatalf("Free with a card refused\n%v\nwant\n%v", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	dbtest.Exec(t, pool, "update billing_accounts set complimentary_since = now()")
	if got := refusedBy(t, c, ws, specs...); got != nil {
		t.Fatalf("complimentary refused %v", got)
	}

	dbtest.Exec(t, pool, `insert into secrets (workspace_id, name, key_id, wrapped_key, nonce, ciphertext)
values ($1, 'HAVE', 'k', '\x00', '\x000000000000000000000000', '\x00')`, uuid.UUID(ws))
	keyed := function("keyed")
	keyed.Secrets = &[]string{"HAVE"}
	if got := refusedGates(t, c, ws, keyed); got != nil {
		t.Fatalf("a secret the workspace has: %v", got)
	}
	keyed.Secrets = &[]string{"HAVE", "TOKEN"}
	if got := refusedGates(t, c, ws, keyed); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.MissingSecrets}) {
		t.Fatalf("a secret the workspace lacks: %v", got)
	}

	keyed.Secrets = nil
	keyed.Volumes = &[]apitypes.VolumeMountSpec{{Name: "videos", CloudBucket: &apitypes.CloudBucketSpec{
		Bucket: "my-videos", Region: new("us-east-2"), AccessKeySecret: "HAVE", SecretKeySecret: "TOKEN",
	}}}
	if got := refusedGates(t, c, ws, keyed); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.MissingSecrets}) {
		t.Fatalf("a bucket whose key the workspace lacks: %v", got)
	}
	keyed.Volumes = nil

	keyed.Secrets = &[]string{secrets.DatabasePrefix + "SHOP_URL"}
	if plan, err := c.PlanDeployment(t.Context(), ws, "shop", apitypes.DeploymentRequest{
		Workloads: []apitypes.WorkloadSpec{keyed},
	}); err != nil || plan.Items[0].Refusals != nil {
		t.Fatalf("a plan refuses the database its deploy creates: %+v, %v", plan, err)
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
	dbtest.Exec(t, pool, `
with owner as (select user_id from workspace_members where workspace_id = $1 and role = 'owner'),
     conn as (insert into cloud_connections (account_id, aws_account_id, phase) select user_id, '123456789012', 'ready' from owner returning id)
update workspaces set connection_id = (select id from conn) where id = $1`, uuid.UUID(ws))
	if got := refusedGates(t, c, ws, train); got != nil {
		t.Fatalf("%s in a connected account: %v", soon, got)
	}
}

func TestDeployRefusesARootDiskSmallerThanItsImage(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	const imageBytes = rootdisk.MinBytes
	dbtest.Exec(t, pool, `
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
insert into image_reference_layers (reference, position, layer_id) select 'registry/repo@sha256:1', 0, id from layer`, uuid.UUID(ws), imageBytes/imagefs.FrameSize)
	box := devbox("box", imageBytes)
	box.Image.ImageId = new("img_000000000000000000000001")
	if got := refusedGates(t, c, ws, box); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.DiskImage}) {
		t.Fatalf("a root the size of its image: %v", got)
	}
	dbtest.Exec(t, pool, "insert into disks (workspace_id, name, size_bytes) values ($1, 'box', $2)", uuid.UUID(ws), imageBytes)
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("a redeploy of a seeded root: %v", got)
	}
	box.Disks = &[]apitypes.DiskMountSpec{{Name: "box", SizeBytes: rootdisk.Needed(imageBytes), MountPath: "/"}}
	if got := refusedBy(t, c, ws, box); got != nil {
		t.Fatalf("a root of the size its image needs: %v", got)
	}

	if got := refusedGates(t, c, ws, devbox("small", rootdisk.MinBytes/2)); !slices.Equal(got, []apitypes.DeploymentGate{apitypes.DiskMinimum}) {
		t.Fatalf("a devbox root below the minimum: %v", got)
	}
	work := function("work")
	work.Disks = &[]apitypes.DiskMountSpec{{Name: "work", SizeBytes: 2 << 30, MountPath: "/"}}
	if got := refusedGates(t, c, ws, work); got != nil {
		t.Fatalf("a function's 2 GiB disk at /: %v", got)
	}
}

func TestDeployHoldsTheAccountsWarmMinimumsToItsConcurrency(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	account(t, pool, ws, billing.TermsFree, true)
	free := plan(t, billing.PlanFree)
	_, offered := comingSoonGPU(t)
	warm := func(name string, floor int, gpu bool) apitypes.WorkloadSpec {
		spec := function(name)
		if gpu {
			spec.Resources.Gpu = &[]apitypes.GpuType{offered}
		}
		spec.Autoscaler = &apitypes.Autoscaler{MinContainers: new(floor), MaxContainers: new(floor)}
		return spec
	}
	halfCPU, halfGPU := free.MaxCPUContainers/2+1, free.MaxGPUs/2+1
	if got := refusedBy(t, c, ws, warm("a", halfCPU, false), warm("b", halfCPU, false), warm("g", halfGPU, true), warm("h", halfGPU, true)); !slices.Equal(got,
		[]string{"a warm_floor", "b warm_floor", "g warm_floor", "h warm_floor"}) {
		t.Fatalf("two halves of each pool in one deploy: %v", got)
	}
	deploy(t, c, ws, false, warm("a", halfCPU, false))
	if got := refusedBy(t, c, ws, warm("a", halfCPU, false)); got != nil {
		t.Fatalf("a redeploy counted its own minimum twice: %v", got)
	}
	if _, err := c.Deploy(t.Context(), ws, "other", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{warm("b", halfCPU, false)}}); !errors.As(err, new(*RefusedError)) {
		t.Fatalf("a second app's minimum over the first's: %v", err)
	}
	if got := refusedBy(t, c, ws, warm("b", halfCPU, false)); !slices.Equal(got, []string{"b warm_floor"}) {
		t.Fatalf("a deploy that keeps the warm function: %v", got)
	}
	prune := true
	if _, err := c.Deploy(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{warm("b", halfCPU, false)}, Prune: &prune}); err != nil {
		t.Fatalf("a deploy that prunes the warm function: %v", err)
	}
}

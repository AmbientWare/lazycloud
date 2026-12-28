package compute_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

// runOf makes the release of a run pinned to gpu-1, which has no version.
func runOf(t *testing.T, o owners, deployed uuid.UUID) uuid.UUID {
	t.Helper()
	return dbtest.One[uuid.UUID](t, o.pool, `
insert into releases (workload_id, version, spec, spec_digest, source_sha256)
select workload_id, null, spec || '{"placement": {"machine": "gpu-1"}}', sha256('run'), sha256('src') from releases where id = $1 returning id`, deployed)
}

func submit(t *testing.T, o owners, workspace uuid.UUID, app string, release *uuid.UUID) (execution.TaskID, error) {
	t.Helper()
	tasks, err := o.execution.Submit(t.Context(), execution.SubmitRequest{
		Workspace: identity.WorkspaceID(workspace), App: app, Function: "f", Release: release,
		Inputs: []execution.TaskInput{{Arguments: []byte(`{"args": [], "kwargs": {}}`)}},
	})
	if err != nil {
		return execution.TaskID{}, err
	}
	return tasks[0].ID, nil
}

func TestRunsPinnedToAnUnavailableMachineFailAtOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	publish(t, o.compute)
	spec := `{"max_pending_tasks": 10, "resources": {"cpu_millis": 1000, "memory_mib": 1024}, "placement": {"machine": "gpu-1"}}`
	deployed := deploy(t, o.pool, dev, "train", spec)
	runRelease := runOf(t, o, deployed)

	submits := func(release *uuid.UUID) error {
		_, err := submit(t, o, dev, "train", release)
		return err
	}
	pinned := apitypes.WorkloadSpec{Placement: &apitypes.Placement{Machine: new("gpu-1")}}
	if err := submits(&runRelease); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("run pinned to a machine that never joined: %v, want Invalid", err)
	}
	if err := o.compute.CheckPlacement(ctx, identity.WorkspaceID(dev), pinned); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("deploy pinned to a machine that never joined: %v, want Invalid", err)
	}

	instance := func() error {
		_, err := o.execution.CreateInstance(ctx, identity.WorkspaceID(dev), execution.InstanceRequest{Release: &runRelease, Shell: true})
		return err
	}
	host, _ := joinMachine(t, o, alice, dev)
	if err := submits(&runRelease); err != nil {
		t.Fatalf("run pinned to a ready machine: %v", err)
	}
	if err := instance(); err != nil {
		t.Fatalf("instance pinned to a ready machine: %v", err)
	}

	dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() - interval '1 minute' where id = $1", uuid.UUID(host))
	if err := submits(&runRelease); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("run pinned to an offline machine: %v, want Conflict", err)
	}
	if err := instance(); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("instance pinned to an offline machine: %v, want Conflict", err)
	}
	if err := submits(nil); err != nil {
		t.Fatalf("deployed call pinned to an offline machine: %v, want it admitted to wait", err)
	}
	if err := submits(&deployed); err != nil {
		t.Fatalf("call that names the deployed release, as one over its URL or a rerun does, while its machine is offline: %v, want it admitted to wait", err)
	}
	if err := o.compute.CheckPlacement(ctx, identity.WorkspaceID(dev), pinned); err != nil {
		t.Fatalf("deploy pinned to an offline machine that exists: %v", err)
	}
}

func TestADockerWorkloadIsRefusedOnlyOnAMachineThatSaidItCannotRunOne(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	publish(t, o.compute)
	spec := `{"max_pending_tasks": 10, "docker_enabled": true, "resources": {"cpu_millis": 1000, "memory_mib": 1024}, "placement": {"machine": "gpu-1"}}`
	deployed := deploy(t, o.pool, dev, "dockerd", spec)
	runRelease := runOf(t, o, deployed)
	cmd, err := o.compute.CreateMachineJoin(ctx, compute.MachineJoin{Account: alice, Name: "gpu-1", Workspaces: []uuid.UUID{dev}})
	if err != nil {
		t.Fatal(err)
	}
	docker := apitypes.WorkloadSpec{DockerEnabled: new(true), Placement: &apitypes.Placement{Machine: new("gpu-1")}}
	plain := apitypes.WorkloadSpec{Placement: docker.Placement}
	deploys := func(spec apitypes.WorkloadSpec) error {
		return o.compute.CheckPlacement(ctx, identity.WorkspaceID(dev), spec)
	}
	runs := func() error {
		_, err := submit(t, o, dev, "dockerd", &runRelease)
		return err
	}

	if err := deploys(docker); err != nil {
		t.Fatalf("docker_enabled deploy pinned to a machine that has not connected: %v, want it accepted to wait", err)
	}
	if err := runs(); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("docker_enabled run pinned to a machine that has not connected: %v, want Conflict as for an offline machine", err)
	}

	host, _, err := o.compute.Enroll(ctx, joinToken(t, cmd), compute.HostReport{Hostname: "gpu-1", Capacity: machineCapacity})
	if err != nil {
		t.Fatal(err)
	}
	says := func(abilities *compute.Abilities) {
		t.Helper()
		openSession(t, o, host, compute.SessionOpen{BootID: "boot", Capacity: machineCapacity, Abilities: abilities})
	}
	says(&compute.Abilities{Docker: false})
	if err := deploys(docker); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("docker_enabled deploy pinned to a machine that said it cannot run one: %v, want Invalid", err)
	}
	if err := runs(); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("docker_enabled run pinned to a machine that said it cannot run one: %v, want Invalid", err)
	}
	if n := dbtest.One[int](t, o.pool, "select count(*) from tasks"); n != 0 {
		t.Fatalf("the refused runs left %d tasks to start on the machine", n)
	}
	if err := deploys(plain); err != nil {
		t.Fatalf("deploy without docker_enabled pinned to the machine: %v", err)
	}

	for name, abilities := range map[string]*compute.Abilities{
		"said it runs Docker workloads":   {Docker: true},
		"runs an agent that does not say": nil,
	} {
		says(abilities)
		if err := deploys(docker); err != nil {
			t.Fatalf("docker_enabled deploy pinned to a machine that %s: %v", name, err)
		}
		if err := runs(); err != nil {
			t.Fatalf("docker_enabled run pinned to a machine that %s: %v", name, err)
		}
	}
}

func TestADiskWorkloadIsRefusedOnAMachineThatSaidItHasNoRoomForItsDisks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	publish(t, o.compute)
	disks := []apitypes.DiskMountSpec{{Name: "data", MountPath: "/data", SizeBytes: 1 << 30}, {Name: "cache", MountPath: "/cache", SizeBytes: 1 << 30}}
	spec := apitypes.WorkloadSpec{Name: "box", Disks: &disks, Placement: &apitypes.Placement{Machine: new("gpu-1")}}
	deploys := func() error { return o.compute.CheckPlacement(ctx, identity.WorkspaceID(dev), spec) }

	cmd, err := o.compute.CreateMachineJoin(ctx, compute.MachineJoin{Account: alice, Name: "gpu-1", Workspaces: []uuid.UUID{dev}})
	if err != nil {
		t.Fatal(err)
	}
	host, _, err := o.compute.Enroll(ctx, joinToken(t, cmd), compute.HostReport{Hostname: "gpu-1", Capacity: machineCapacity})
	if err != nil {
		t.Fatal(err)
	}
	if err := deploys(); err != nil {
		t.Fatalf("disk workload pinned to a machine that has not connected: %v, want it accepted to wait", err)
	}
	for slots, refused := range map[int]bool{0: true, 1: true, 2: false} {
		capacity := machineCapacity
		capacity.DiskSlots = slots
		openSession(t, o, host, compute.SessionOpen{BootID: "boot", Capacity: capacity})
		err := deploys()
		if got := apitypes.CodeOf(err) == apitypes.InvalidRequest; got != refused {
			t.Fatalf("two disks pinned to a machine with room for %d: %v, want refused %t", slots, err, refused)
		}
	}
}

func TestARunAdmittedJustBeforeItsMachineIsLostFailsWithTheMachine(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	publish(t, o.compute)
	spec := `{"max_pending_tasks": 10, "resources": {"cpu_millis": 1000, "memory_mib": 1024}, "placement": {"machine": "gpu-1"}}`
	deployed := deploy(t, o.pool, dev, "train", spec)
	runRelease := runOf(t, o, deployed)
	host, _ := joinMachine(t, o, alice, dev)
	task := func(id execution.TaskID) (status, failure string) {
		t.Helper()
		if err := o.pool.QueryRow(ctx, "select status, coalesce(failure ->> 'message', '') from tasks where id = $1", uuid.UUID(id)).Scan(&status, &failure); err != nil {
			t.Fatal(err)
		}
		return status, failure
	}

	run, err := submit(t, o, dev, "train", &runRelease)
	if err != nil {
		t.Fatalf("run sent while the machine still counts as online: %v", err)
	}
	call, err := submit(t, o, dev, "train", nil)
	if err != nil {
		t.Fatal(err)
	}
	named, err := submit(t, o, dev, "train", &deployed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.execution.Plan(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	if n := place(t, o); n != 2 {
		t.Fatalf("placed %d containers on the machine, want the run's and the deployment's", n)
	}

	dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() - make_interval(secs => $2) where id = $1", uuid.UUID(host), (2 * compute.LivenessTimeout).Seconds())
	dbtest.ServingServer(t, o.pool)
	if err := o.execution.ReleaseLostHosts(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	_, refused := submit(t, o, dev, "train", &runRelease)
	if apitypes.CodeOf(refused) != apitypes.Conflict {
		t.Fatalf("run pinned to the lost machine: %v, want Conflict", refused)
	}
	if status, failure := task(run); status != string(execution.TaskFailed) || failure == "" || !strings.Contains(refused.Error(), failure) {
		t.Fatalf("the queued run is %s (%q), want failed with the reason a new run gets: %v", status, failure, refused)
	}
	for name, id := range map[string]execution.TaskID{"the deployed call": call, "the call that named the deployed release": named} {
		if status, _ := task(id); status != string(execution.TaskQueued) {
			t.Fatalf("%s is %s, want queued until the machine returns", name, status)
		}
	}
	if _, err := o.execution.Plan(ctx, discard()); err != nil {
		t.Fatal(err)
	}
	if live := dbtest.One[int](t, o.pool, "select count(*) from containers where release_id = $1 and state <> 'stopped'", runRelease); live != 0 {
		t.Fatalf("%d containers wait for the lost machine on behalf of the failed run", live)
	}
}

func TestAQueuedRunFailsWhenItsMachineIsRemovedOrStopsServingItsWorkspace(t *testing.T) {
	t.Parallel()
	for name, stopServing := range map[string]func(*testing.T, owners, identity.UserID, uuid.UUID){
		"removed": func(t *testing.T, o owners, account identity.UserID, _ uuid.UUID) {
			if err := o.compute.DeleteMachine(t.Context(), account, "gpu-1"); err != nil {
				t.Fatal(err)
			}
		},
		"dropped from the workspace": func(t *testing.T, o owners, account identity.UserID, other uuid.UUID) {
			if _, err := o.compute.UpdateMachineWorkspaces(t.Context(), account, "gpu-1", []uuid.UUID{other}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			o := newOwners(t, machineConfig())
			alice := newUser(t, o.pool, "alice@example.com")
			dev, other := newWorkspace(t, o.pool, "dev", alice), newWorkspace(t, o.pool, "other", alice)
			publish(t, o.compute)
			runRelease := runOf(t, o, deploy(t, o.pool, dev, "train",
				`{"max_pending_tasks": 10, "resources": {"cpu_millis": 1000, "memory_mib": 1024}}`))
			joinMachine(t, o, alice, dev, other)
			queued, err := submit(t, o, dev, "train", &runRelease)
			if err != nil {
				t.Fatalf("run pinned to a ready machine: %v", err)
			}

			stopServing(t, o, alice, other)
			_, refused := submit(t, o, dev, "train", &runRelease)
			if apitypes.CodeOf(refused) != apitypes.InvalidRequest {
				t.Fatalf("run pinned to a machine that no longer serves the workspace: %v, want Invalid", refused)
			}
			var status, failure string
			if err := o.pool.QueryRow(ctx, "select status, coalesce(failure ->> 'message', '') from tasks where id = $1",
				uuid.UUID(queued)).Scan(&status, &failure); err != nil {
				t.Fatal(err)
			}
			if status != string(execution.TaskFailed) || failure == "" || !strings.Contains(refused.Error(), failure) {
				t.Fatalf("the queued run is %s (%q), want failed with the reason a new run gets: %v", status, failure, refused)
			}
		})
	}
}

func TestAnImageIsRefusedWhereNoHostOfItsArchitectureRunsIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	publish(t, o.compute)
	image := func(architecture string) *apitypes.ImageId {
		return new(dbtest.One[string](t, o.pool, `
with image as (
    insert into images (digest, id, dockerfile, python_version, architecture)
    values (sha256($1::text::bytea), 'img_' || substr(encode(sha256($1::text::bytea), 'hex'), 1, 24), 'FROM scratch', '3.12', $1::text)
    returning id, digest
), owned as (insert into workspace_images (workspace_id, image_digest) select $2, digest from image)
select id from image`, architecture, dev))
	}
	images := map[string]*apitypes.ImageId{"amd64": image("amd64"), "arm64": image("arm64")}
	deploys := func(architecture string, pinned bool) error {
		spec := apitypes.WorkloadSpec{Name: "train"}
		spec.Image.ImageId = images[architecture]
		if pinned {
			spec.Placement = &apitypes.Placement{Machine: new("gpu-1")}
		}
		return o.compute.CheckPlacement(ctx, identity.WorkspaceID(dev), spec)
	}

	cmd, err := o.compute.CreateMachineJoin(ctx, compute.MachineJoin{Account: alice, Name: "gpu-1", Workspaces: []uuid.UUID{dev}})
	if err != nil {
		t.Fatal(err)
	}
	if got := gpu1(t, o, alice).Architecture; got != "" {
		t.Fatalf("a machine that has not joined is listed as %q, want no architecture", got)
	}
	for architecture := range images {
		if err := deploys(architecture, true); err != nil {
			t.Fatalf("%s image pinned to a machine that has not joined: %v, want it accepted to wait", architecture, err)
		}
	}

	if _, _, err := o.compute.Enroll(ctx, joinToken(t, cmd), compute.HostReport{Hostname: "gpu-1", Capacity: machineCapacity, Architecture: "arm64"}); err != nil {
		t.Fatal(err)
	}
	if got := gpu1(t, o, alice).Architecture; got != "arm64" {
		t.Fatalf("a machine that joined as arm64 is listed as %q", got)
	}
	if err := deploys("arm64", true); err != nil {
		t.Fatalf("arm64 image pinned to an arm64 machine: %v", err)
	}
	if err := deploys("", true); err != nil {
		t.Fatalf("the platform image pinned to an arm64 machine: %v", err)
	}
	namesBoth := func(err error) bool {
		return apitypes.CodeOf(err) == apitypes.InvalidRequest && strings.Contains(err.Error(), "arm64") && strings.Contains(err.Error(), "amd64")
	}
	if err := deploys("amd64", true); !namesBoth(err) {
		t.Fatalf("amd64 image pinned to an arm64 machine: %v, want Invalid naming both architectures", err)
	}

	spec := `{"max_pending_tasks": 10, "image": {"image_id": "` + *images["amd64"] + `"}, "resources": {"cpu_millis": 1000, "memory_mib": 1024}, "placement": {"machine": "gpu-1"}}`
	run := runOf(t, o, deploy(t, o.pool, dev, "train", spec))
	if _, err := submit(t, o, dev, "train", &run); !namesBoth(err) {
		t.Fatalf("run of an amd64 image pinned to an arm64 machine: %v, want Invalid naming both architectures", err)
	}

	for architecture := range images {
		err := deploys(architecture, false)
		if slices.Contains(compute.FleetArchitectures(false), architecture) {
			if err != nil {
				t.Fatalf("%s image pinned to no machine: %v", architecture, err)
			}
			continue
		}
		if apitypes.CodeOf(err) != apitypes.InvalidRequest || !strings.Contains(err.Error(), architecture) || !strings.Contains(err.Error(), "machine") {
			t.Fatalf("%s image pinned to no machine: %v, want Invalid saying a joined %s machine runs it", architecture, err, architecture)
		}
	}
}

func TestARestoreIsRefusedOnAPinnedMachineWithAnotherProcessor(t *testing.T) {
	t.Parallel()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	publish(t, o.compute)
	host, _ := joinMachine(t, o, alice, dev)
	release := newRelease(t, o.pool, dev, `{"kind": "sandbox", "resources": {"cpu_millis": 1000, "memory_mib": 1024}, "placement": {"machine": "gpu-1"}}`)
	dbtest.Exec(t, o.pool, "update workloads set kind = 'sandbox'")
	taken, has := cpu.X86("GenuineIntel", 6, 143, true), cpu.X86("AuthenticAMD", 25, 1, true)
	pendingRestore(t, o.pool, dev, release, taken)
	snapshot := dbtest.One[uuid.UUID](t, o.pool, "select id from memory_snapshots")
	restore := func(on cpu.Processor) error {
		dbtest.Exec(t, o.pool, "update hosts set processor = nullif($2, '') where id = $1", uuid.UUID(host), string(on))
		_, err := o.execution.CreateInstance(t.Context(), identity.WorkspaceID(dev), execution.InstanceRequest{Snapshot: &snapshot})
		return err
	}
	if err := restore(has); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Errorf("restore on a machine with another processor: %v, want Conflict", err)
	}
	for _, on := range []cpu.Processor{taken, ""} {
		if err := restore(on); err != nil {
			t.Errorf("restore on a machine with processor %q: %v", on, err)
		}
	}
}

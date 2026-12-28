package compute_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func constrained(t *testing.T, o owners, workspace uuid.UUID, specs ...string) []*uuid.UUID {
	t.Helper()
	ids := make([]uuid.UUID, len(specs))
	for n, spec := range specs {
		ids[n] = pendingContainer(t, o.pool, workspace, newRelease(t, o.pool, workspace, spec), 1000, gib)
	}
	place(t, o)
	out := make([]*uuid.UUID, len(ids))
	for n, id := range ids {
		out[n] = containerHost(t, o.pool, id)
	}
	return out
}

func on(got *uuid.UUID, host compute.HostID) bool { return got != nil && *got == uuid.UUID(host) }

func TestWorkIsPlacedOnlyOnAHostThatMeetsItsConstraints(t *testing.T) {
	t.Parallel()
	t.Run("GPU model and free cards", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, compute.Config{})
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		a10 := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, CPU: 16000, Memory: 64 * gib, GPUType: "A10G", GPUCount: 1})
		t4 := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, CPU: 16000, Memory: 64 * gib, GPUType: "T4", GPUCount: 4})
		held := newRelease(t, o.pool, dev, `{"resources": {"gpu": ["T4"]}}`)
		dbtest.Exec(t, o.pool, `insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes, gpu_count, assigned_at)
	select $1, $2, workload_id, 'ready', $3, 1, 1000, 1 << 30, release_gpus(spec), now() from releases where id = $2`, dev, held, uuid.UUID(t4))

		got := constrained(t, o, dev,
			`{"resources": {"gpu": ["L4", "T4"], "gpu_count": 2}}`,
			`{"resources": {"gpu": ["H100"]}}`,
			`{"resources": {"gpu": ["A10G"]}}`,
		)
		if !on(got[0], t4) {
			t.Errorf("two of L4 or T4 went to %v, want the T4 host", got[0])
		}
		if got[1] != nil {
			t.Errorf("H100 work went to %v; no host has that model", got[1])
		}
		if !on(got[2], a10) {
			t.Errorf("A10G work went to %v, want the A10G host", got[2])
		}
		got = constrained(t, o, dev,
			`{"resources": {"gpu": ["T4"], "gpu_count": 2}}`,
			`{"resources": {"gpu": ["any"]}}`,
			`{"resources": {"gpu": ["any"]}}`,
		)
		if got[0] != nil {
			t.Errorf("two T4s went to %v with one free", got[0])
		}
		if (got[1] == nil) == (got[2] == nil) || (!on(got[1], t4) && !on(got[2], t4)) {
			t.Errorf("any-GPU work went to %v and %v, want exactly one on the last free T4", got[1], got[2])
		}
	})
	t.Run("region and zone", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, compute.Config{})
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		east := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketOnDemand, CPU: 16000, Memory: 64 * gib,
			Region: "us-east-2", Zone: "us-east-2a", ZoneID: "use2-az1"})
		west := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketOnDemand, CPU: 16000, Memory: 64 * gib,
			Region: "us-west-1", Zone: "us-west-1b", ZoneID: "usw1-az3"})

		got := constrained(t, o, dev,
			`{"placement": {"region": "us-west"}}`,
			`{"placement": {"availability_zone": "use2-az1"}}`,
			`{"placement": {"availability_zone": "us-west-1b"}}`,
			`{"placement": {"region": "us-east", "availability_zone": "us-west-1b"}}`,
			`{"placement": {"region": "eu-central"}}`,
		)
		if !on(got[0], west) {
			t.Errorf("us-west work went to %v, want the us-west-1 host", got[0])
		}
		if !on(got[1], east) {
			t.Errorf("work pinned to zone id use2-az1 went to %v, want the us-east-2a host", got[1])
		}
		if !on(got[2], west) {
			t.Errorf("work pinned to zone us-west-1b went to %v, want the us-west-1 host", got[2])
		}
		if got[3] != nil || got[4] != nil {
			t.Errorf("work whose region and zone no host matches went to %v and %v", got[3], got[4])
		}
	})
	t.Run("the processor a memory snapshot was taken on", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, compute.Config{})
		dev := newWorkspace(t, o.pool, "dev", newUser(t, o.pool, "alice@example.com"))
		amd, intel, other := cpu.X86("AuthenticAMD", 25, 1, true), cpu.X86("GenuineIntel", 6, 143, true), cpu.X86("GenuineIntel", 6, 106, true)
		tight, roomy := compute.TestHost{CPU: 4000, Memory: 8 * gib}, compute.TestHost{CPU: 64000, Memory: 256 * gib}
		onAMD, onIntel := compute.NewTestHost(t, o.pool, tight), compute.NewTestHost(t, o.pool, roomy)
		dbtest.Exec(t, o.pool, "update hosts set processor = case when id = $1 then $2 else $3 end", uuid.UUID(onAMD), string(amd), string(intel))
		release := newRelease(t, o.pool, dev, `{}`)
		cases := []struct {
			name      string
			container uuid.UUID
			want      *compute.HostID
		}{
			{"taken on Intel", pendingRestore(t, o.pool, dev, release, intel), &onIntel},
			{"taken on AMD", pendingRestore(t, o.pool, dev, release, amd), &onAMD},
			{"taken on a processor no host has", pendingRestore(t, o.pool, dev, release, other), nil},
			{"taken before processors were recorded", pendingRestore(t, o.pool, dev, release, ""), &onAMD},
		}
		place(t, o)
		for _, c := range cases {
			if got := containerHost(t, o.pool, c.container); (got == nil) != (c.want == nil) || c.want != nil && !on(got, *c.want) {
				t.Errorf("the restore of a snapshot %s went to %v, want %v", c.name, got, c.want)
			}
		}
		dbtest.Exec(t, o.pool, "update hosts set processor = null")
		if got := constrained(t, o, dev, `{}`); got[0] == nil {
			t.Error("work that restores nothing waits on hosts that have not said their processor")
		}
	})
	t.Run("CPU work stays off fleet GPU instances but runs on GPU machines", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, machineConfig())
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, CPU: 16000, Memory: 64 * gib, GPUType: "L4", GPUCount: 1})
		publish(t, o.compute)
		cmd, err := o.compute.CreateMachineJoin(t.Context(), compute.MachineJoin{Account: alice, Name: "gpu-box", Workspaces: []uuid.UUID{dev}})
		if err != nil {
			t.Fatal(err)
		}
		gpu := compute.Capacity{CPUMillis: 8000, MemoryBytes: 16 * gib, GPUType: "L40S", GPUCount: 2}
		machine, _, err := o.compute.Enroll(t.Context(), joinToken(t, cmd), compute.HostReport{Hostname: "gpu-box", Capacity: gpu})
		if err != nil {
			t.Fatal(err)
		}
		openSession(t, o, machine, compute.SessionOpen{BootID: "boot", Capacity: gpu})

		got := constrained(t, o, dev, `{}`, `{"placement": {"machine": "gpu-box"}}`)
		if got[0] != nil {
			t.Errorf("CPU work went to %v; the only platform host is a fleet GPU instance", got[0])
		}
		if !on(got[1], machine) {
			t.Errorf("CPU work pinned to a GPU machine went to %v, want the machine", got[1])
		}
		operator := compute.NewTestHost(t, o.pool, compute.TestHost{GPUType: "T4", GPUCount: 1})
		if got := constrained(t, o, dev, `{}`); !on(got[0], operator) {
			t.Errorf("CPU work went to %v, want the operator's GPU host, which runs what it is sent", got[0])
		}
	})
	t.Run("movable CPU work fills a fleet GPU instance only while it runs GPU work", func(t *testing.T) {
		t.Parallel()
		o := newOwners(t, compute.Config{})
		alice := newUser(t, o.pool, "alice@example.com")
		dev := newWorkspace(t, o.pool, "dev", alice)
		gpuHost := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketSpot, CPU: 8000, Memory: 32 * gib, GPUType: "T4", GPUCount: 1})
		cpuHost := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketSpot, CPU: 8000, Memory: 32 * gib})
		const moves, stays = `{"kind": "function"}`, `{"kind": "pod"}`
		if got := constrained(t, o, dev, moves); !on(got[0], cpuHost) {
			t.Fatalf("CPU work went to %v, want the CPU host while the GPU instance runs no GPU work", got[0])
		}
		if got := constrained(t, o, dev, `{"kind": "function", "resources": {"gpu": ["T4"]}}`); !on(got[0], gpuHost) {
			t.Fatalf("GPU work went to %v, want the GPU instance", got[0])
		}
		if got := constrained(t, o, dev, moves, stays); !on(got[0], gpuHost) || !on(got[1], cpuHost) {
			t.Fatalf("CPU work that can move went to %v and a pod to %v; want the GPU instance, then the CPU host", got[0], got[1])
		}
	})
}

func TestAssignmentRecordsWhoseMachineAndWhichGPUBillingPrices(t *testing.T) {
	t.Parallel()
	o := newOwners(t, machineConfig())
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	fleet := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, CPU: 16000, Memory: 64 * gib, GPUType: "L4", GPUCount: 1})
	publish(t, o.compute)
	cmd, err := o.compute.CreateMachineJoin(t.Context(), compute.MachineJoin{Account: alice, Name: "gpu-box", Workspaces: []uuid.UUID{dev}})
	if err != nil {
		t.Fatal(err)
	}
	gpu := compute.Capacity{CPUMillis: 8000, MemoryBytes: 16 * gib, GPUType: "L40S", GPUCount: 2}
	machine, _, err := o.compute.Enroll(t.Context(), joinToken(t, cmd), compute.HostReport{Hostname: "gpu-box", Capacity: gpu})
	if err != nil {
		t.Fatal(err)
	}
	openSession(t, o, machine, compute.SessionOpen{BootID: "boot", Capacity: gpu})
	onFleet := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"resources": {"gpu": ["L4"]}}`), 1000, gib)
	onMachine := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"resources": {"gpu": ["L40S"]}, "placement": {"machine": "gpu-box"}}`), 1000, gib)
	cpuOnMachine := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"machine": "gpu-box"}}`), 1000, gib)
	dbtest.Exec(t, o.pool, "update containers set gpu_count = 1 where id = any($1)", []uuid.UUID{onFleet, onMachine})
	place(t, o)
	for _, want := range []struct {
		container uuid.UUID
		host      compute.HostID
		gpu       string
		owner     string
	}{
		{onFleet, fleet, "L4", "platform_fleet"},
		{onMachine, machine, "L40S", "self_hosted"},
		{cpuOnMachine, machine, "", "self_hosted"},
	} {
		var gpuType, owner string
		if err := o.pool.QueryRow(t.Context(), "select gpu_type, billing_owner from containers where id = $1", want.container).Scan(&gpuType, &owner); err != nil {
			t.Fatal(err)
		}
		if h := containerHost(t, o.pool, want.container); !on(h, want.host) || gpuType != want.gpu || owner != want.owner {
			t.Errorf("container on %v records GPU %q and owner %s, want %q and %s", h, gpuType, owner, want.gpu, want.owner)
		}
	}
}

func TestNonPreemptibleWorkNeverRunsOnSpot(t *testing.T) {
	t.Parallel()
	o := newOwners(t, compute.Config{})
	alice := newUser(t, o.pool, "alice@example.com")
	dev := newWorkspace(t, o.pool, "dev", alice)
	spot := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketSpot, Region: "us-east-2"})
	strict := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{"placement": {"preemptible": false}}`), 1000, gib)
	loose := pendingContainer(t, o.pool, dev, newRelease(t, o.pool, dev, `{}`), 1000, gib)

	place(t, o)
	if h := containerHost(t, o.pool, strict); h != nil {
		t.Fatalf("non-preemptible work went to %v, a spot host", h)
	}
	if h := containerHost(t, o.pool, loose); !on(h, spot) {
		t.Fatalf("preemptible work went to %v, want the spot host", h)
	}
	onDemand := compute.NewTestHost(t, o.pool, compute.TestHost{Provider: compute.ProviderAWS, Market: compute.MarketOnDemand, Region: "us-east-2"})
	place(t, o)
	if h := containerHost(t, o.pool, strict); !on(h, onDemand) {
		t.Fatalf("non-preemptible work went to %v, want the on-demand host", h)
	}

	dbtest.Exec(t, o.pool, "update hosts set hands_back_at = now() where id = $1", uuid.UUID(onDemand))
	dbtest.Exec(t, o.pool, "update hosts set last_seen_at = now() - interval '1 hour' where id = $1", uuid.UUID(spot))
	got := constrained(t, o, dev, `{"placement": {"preemptible": false}}`, `{}`)
	if !on(got[0], onDemand) || got[1] != nil {
		t.Fatalf("on a host handing work back, work that cannot run on Spot went to %v and Spot-tolerant work to %v; want the host, and none", got[0], got[1])
	}
}

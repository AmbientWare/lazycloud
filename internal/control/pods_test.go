package control

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

func pod(name string, kind apitypes.PodKind) apitypes.WorkloadSpec {
	spec := function(name)
	spec.Kind, spec.Runtime, spec.Handler = apitypes.WorkloadKindPod, nil, nil
	if kind == apitypes.PodKindSandbox {
		spec.Kind = apitypes.WorkloadKindSandbox
	}
	spec.Pod = &apitypes.PodSpec{Kind: kind, Command: &[]string{"python", "-m", "http.server", "8080"}, Ports: &map[string]int{"http": 8080}}
	return spec
}

func TestPodDefinitionsRejectWhatTheyCannotRun(t *testing.T) {
	t.Parallel()
	withDisk := func(s apitypes.WorkloadSpec, name, path string) apitypes.WorkloadSpec {
		s.Disks = &[]apitypes.DiskMountSpec{{Name: name, SizeBytes: 10 << 30, MountPath: path}}
		return s
	}
	idleFor := func(s apitypes.WorkloadSpec, seconds int) apitypes.WorkloadSpec {
		s.KeepWarmSeconds = &seconds
		return s
	}
	scheduled := func(inputs ...apitypes.ClientParameter) apitypes.WorkloadSpec {
		s := function("nightly")
		s.Cron, s.ClientContract = new("@daily"), &apitypes.ClientContract{Parameters: inputs}
		return s
	}
	for name, spec := range map[string]apitypes.WorkloadSpec{
		"schedule without inputs": scheduled(),
		"schedule whose inputs may all be left out": scheduled(
			apitypes.ClientParameter{Name: "day", Kind: apitypes.Either},
			apitypes.ClientParameter{Name: "rest", Kind: apitypes.RestPositional, Required: true},
			apitypes.ClientParameter{Name: "options", Kind: apitypes.RestKeyword, Required: true}),
		"pod":                         pod("web", apitypes.PodKindPod),
		"pod kept up":                 idleFor(pod("web", apitypes.PodKindPod), -1),
		"sandbox":                     pod("box", apitypes.PodKindSandbox),
		"sandbox kept up":             idleFor(pod("box", apitypes.PodKindSandbox), -1),
		"function that stops at once": idleFor(function("f"), 0),
		"web app that stops at once":  idleFor(endpoint("service", apitypes.HttpSpec{Kind: apitypes.HttpKindWeb}), 0),
		"function":                    function("f"),
		"Go function": func() apitypes.WorkloadSpec {
			s := function("f")
			s.Handler, s.Runtime = new("resize"), new(apitypes.Go)
			s.Image = apitypes.ImageSpec{ImageId: new("img_000000000000000000000001")}
			return s
		}(),
		"devbox": withDisk(pod("dev", apitypes.PodKindDevbox), "dev", "/"),
		"web":    endpoint("service", apitypes.HttpSpec{Kind: apitypes.HttpKindWeb}),
	} {
		if _, err := Resolve(spec); err != nil {
			t.Fatalf("a valid %s: %v", name, err)
		}
	}
	cases := map[string]apitypes.WorkloadSpec{
		"handler": func() apitypes.WorkloadSpec { s := pod("web", apitypes.PodKindPod); s.Handler = new("a:b"); return s }(),
		"kind of another section": func() apitypes.WorkloadSpec {
			s := pod("box", apitypes.PodKindSandbox)
			s.Kind = apitypes.WorkloadKindPod
			return s
		}(),
		"schedule with a required input": scheduled(
			apitypes.ClientParameter{Name: "day", Kind: apitypes.Either}, apitypes.ClientParameter{Name: "n", Kind: apitypes.Keyword, Required: true}),
		"function without one":       func() apitypes.WorkloadSpec { s := function("f"); s.Handler = nil; return s }(),
		"function without a runtime": func() apitypes.WorkloadSpec { s := function("f"); s.Runtime = nil; return s }(),
		"Python function without Python": func() apitypes.WorkloadSpec {
			s := function("f")
			s.Image = apitypes.ImageSpec{ImageId: new("img_000000000000000000000001")}
			return s
		}(),
		"Python handler outside a module": func() apitypes.WorkloadSpec { s := function("f"); s.Handler = new("resize"); return s }(),
		"no Python and no image": func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Image = apitypes.ImageSpec{}
			return s
		}(),
		"pod idle for zero seconds":     idleFor(pod("web", apitypes.PodKindPod), 0),
		"sandbox idle for zero seconds": idleFor(pod("box", apitypes.PodKindSandbox), 0),
		"devbox idle for zero seconds":  idleFor(withDisk(pod("dev", apitypes.PodKindDevbox), "dev", "/"), 0),
		"pod idle for less than none":   idleFor(pod("web", apitypes.PodKindPod), -2),
		"devbox without disk":           pod("dev", apitypes.PodKindDevbox),
		"devbox ssh off": func() apitypes.WorkloadSpec {
			s := withDisk(pod("dev", apitypes.PodKindDevbox), "dev", "/")
			s.Pod.Ssh = new(false)
			return s
		}(),
		"root disk on a pod": withDisk(pod("web", apitypes.PodKindPod), "web", "/"),
		"private tcp": func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Pod.Tcp, s.Authorized = new(true), new(true)
			return s
		}(),
		"bad cidr": func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Pod.AllowList = &[]string{"example.com"}
			return s
		}(),
		"checkpoint with docker": func() apitypes.WorkloadSpec {
			s := function("f")
			s.Checkpoint, s.DockerEnabled = &apitypes.CheckpointSpec{}, new(true)
			return s
		}(),
		"checkpoint without readiness": func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Checkpoint = &apitypes.CheckpointSpec{}
			return s
		}(),
		"disk with two containers": func() apitypes.WorkloadSpec {
			s := withDisk(pod("web", apitypes.PodKindPod), "data", "/data")
			s.Autoscaler = &apitypes.Autoscaler{MaxContainers: new(2)}
			return s
		}(),
		"route on a web app": endpoint("service", apitypes.HttpSpec{Kind: apitypes.HttpKindWeb, Route: new("/api")}),
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := Resolve(spec); apitypes.CodeOf(err) != apitypes.InvalidRequest {
				t.Fatalf("resolve = %v, want an invalid request", err)
			}
		})
	}
	dev, err := Resolve(devbox("dev", 10<<30))
	if err != nil || dev.Placement == nil || *dev.Placement.Preemptible {
		t.Fatalf("a devbox resolved to placement %+v, %v; it must not be preemptible", dev.Placement, err)
	}
}

func TestWorkloadsOfEveryKindReadTheirActiveRelease(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	deploy(t, c, ws, false, pod("web", apitypes.PodKindPod), pod("scratch", apitypes.PodKindSandbox))
	page, err := c.ListWorkloads(t.Context(), ws, WorkloadFilter{}, 10, "")
	if err != nil || len(page.Workloads) != 2 {
		t.Fatalf("deployments %+v %v", page.Workloads, err)
	}
	kinds := map[string]apitypes.WorkloadKind{"web": apitypes.WorkloadKindPod, "scratch": apitypes.WorkloadKindSandbox}
	for _, d := range page.Workloads {
		if d.Kind != kinds[d.Name] {
			t.Fatalf("%s is listed as a %s, want a %s", d.Name, d.Kind, kinds[d.Name])
		}
		release, err := c.Release(t.Context(), ws, WorkloadID(d.Id), nil)
		if err != nil {
			t.Fatalf("%s release: %v", d.Name, err)
		}
		if release.Id != *d.ReleaseId || release.Spec.Pod == nil || (*release.Spec.Pod.Ports)["http"] != 8080 {
			t.Fatalf("%s (%s) release %+v, want %v with its pod section", d.Name, d.Kind, release, *d.ReleaseId)
		}
	}
	if _, err := c.Release(t.Context(), ws, WorkloadID(uuid.New()), nil); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("release of an unknown workload: %v", err)
	}
	prepared, err := c.PrepareRelease(t.Context(), ws, "reports", pod("box", apitypes.PodKindSandbox))
	if err != nil {
		t.Fatal(err)
	}
	var kind string
	if err := pool.QueryRow(t.Context(), "select w.kind from workloads w join releases r on r.workload_id = w.id where r.id = $1", prepared.Id).Scan(&kind); err != nil || kind != "sandbox" {
		t.Fatalf("prepared kind %q, %v", kind, err)
	}
}

func TestAPodKeepsItsAddressAndNoOtherPodEverTakesIt(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	addresses := func() map[string]int {
		t.Helper()
		rows, err := pool.Query(t.Context(), `
select w.name, p.index from pod_addresses p join workloads w on w.id = p.workload_id where p.workspace_id = $1`, uuid.UUID(ws))
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]int{}
		for rows.Next() {
			var name string
			var index int
			if err := rows.Scan(&name, &index); err != nil {
				t.Fatal(err)
			}
			out[name] = index
		}
		return out
	}
	deploy(t, c, ws, false, pod("web", apitypes.PodKindPod), function("summarize"))
	if got := addresses(); len(got) != 1 || got["web"] != 1 {
		t.Fatalf("after the first deploy the addresses are %v; want only the pod, at 1", got)
	}
	deploy(t, c, ws, false, pod("web", apitypes.PodKindPod), pod("db", apitypes.PodKindPod))
	if got := addresses(); len(got) != 2 || got["web"] != 1 || got["db"] != 2 {
		t.Fatalf("after a second pod the addresses are %v; want web kept at 1 and db at 2", got)
	}
	db, err := c.FindWorkload(t.Context(), ws, WorkloadRef{App: "reports", Kind: apitypes.WorkloadKindPod, Name: "db"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteWorkload(t.Context(), execution.CallerUser, ws, db); err != nil {
		t.Fatal(err)
	}
	deploy(t, c, ws, false, pod("cache", apitypes.PodKindPod))
	if got := addresses(); got["web"] != 1 || got["cache"] != 3 {
		t.Fatalf("after db was deleted the addresses are %v; want web kept at 1 and cache at 3, not db's", got)
	}
	dbtest.Exec(t, pool, `update pod_addresses set index = $2 where workspace_id = $1 and index = 3`, uuid.UUID(ws), hostproto.LastPodIndex)
	prune := false
	_, err = c.Deploy(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{pod("queue", apitypes.PodKindPod)}, Prune: &prune})
	if !errors.Is(err, execution.ErrPodAddressesExhausted) {
		t.Fatalf("a deploy past the workspace's last address returned %v; want it refused as a reached limit", err)
	}
	if got := addresses(); len(got) != 3 {
		t.Fatalf("the refused deploy left the addresses %v; want the pod not deployed", got)
	}
}

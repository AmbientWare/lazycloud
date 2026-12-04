package control

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

func pod(name string, kind apitypes.PodKind) apitypes.WorkloadSpec {
	spec := function(name)
	spec.Kind, spec.Handler = apitypes.WorkloadKindPod, nil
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
	for name, spec := range map[string]apitypes.WorkloadSpec{
		"pod":      pod("web", apitypes.PodKindPod),
		"sandbox":  pod("box", apitypes.PodKindSandbox),
		"function": function("f"),
		"devbox":   withDisk(pod("dev", apitypes.PodKindDevbox), "dev", "/"),
		"asgi":     endpoint("service", apitypes.HttpSpec{Kind: apitypes.HttpKindAsgi}),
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
		"function without one": func() apitypes.WorkloadSpec { s := function("f"); s.Handler = nil; return s }(),
		"devbox without disk":  pod("dev", apitypes.PodKindDevbox),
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
		"docker with a network policy": func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindSandbox)
			s.DockerEnabled, s.Pod.BlockNetwork = new(true), new(true)
			return s
		}(),
		"bad cidr": func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Pod.AllowList = &[]string{"example.com"}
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
		"route on an ASGI app": endpoint("service", apitypes.HttpSpec{Kind: apitypes.HttpKindAsgi, Route: new("/api")}),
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

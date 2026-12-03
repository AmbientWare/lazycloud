package control

import (
	"errors"
	"strings"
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
	cases := map[string]struct {
		spec   apitypes.WorkloadSpec
		reason string
	}{
		"handler": {func() apitypes.WorkloadSpec { s := pod("web", apitypes.PodKindPod); s.Handler = new("a:b"); return s }(), "not a handler"},
		"kind of another section": {func() apitypes.WorkloadSpec {
			s := pod("box", apitypes.PodKindSandbox)
			s.Kind = apitypes.WorkloadKindPod
			return s
		}(), "does not match"},
		"function without one": {func() apitypes.WorkloadSpec { s := function("f"); s.Handler = nil; return s }(), "handler is required"},
		"devbox without disk":  {pod("dev", apitypes.PodKindDevbox), "needs a root disk"},
		"devbox ssh off": {func() apitypes.WorkloadSpec {
			s := withDisk(pod("dev", apitypes.PodKindDevbox), "dev", "/")
			s.Pod.Ssh = new(false)
			return s
		}(), "cannot turn ssh off"},
		"root disk on a pod": {withDisk(pod("web", apitypes.PodKindPod), "web", "/"), "only a devbox"},
		"private tcp": {func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Pod.Tcp, s.Authorized = new(true), new(true)
			return s
		}(), "requires a public Pod"},
		"docker with a network policy": {func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindSandbox)
			s.DockerEnabled, s.Pod.BlockNetwork = new(true), new(true)
			return s
		}(), "cannot be combined"},
		"bad cidr": {func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Pod.AllowList = &[]string{"example.com"}
			return s
		}(), "not an IP address"},
		"checkpoint without readiness": {func() apitypes.WorkloadSpec {
			s := pod("web", apitypes.PodKindPod)
			s.Checkpoint = &apitypes.CheckpointSpec{}
			return s
		}(), "checkpoint_readiness_path"},
		"disk with two containers": {func() apitypes.WorkloadSpec {
			s := withDisk(pod("web", apitypes.PodKindPod), "data", "/data")
			s.Autoscaler = &apitypes.Autoscaler{MaxContainers: new(2)}
			return s
		}(), "runs one container"},
		"route on an ASGI app": {endpoint("service", apitypes.HttpSpec{Kind: apitypes.HttpKindAsgi, Route: new("/api")}), "apply to endpoints"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := Resolve(c.spec)
			if apitypes.CodeOf(err) != apitypes.InvalidRequest || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("resolve = %v, want %q", err, c.reason)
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

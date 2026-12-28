package control

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

func withConcurrency(spec apitypes.WorkloadSpec, n int) apitypes.WorkloadSpec {
	spec.Concurrency = &n
	return spec
}

func TestAppPauseResumeAndDeleteFreeTheName(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	first := deploy(t, c, ws, false, function("summarize"))
	if _, err := c.Deploy(t.Context(), ws, "billing", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{function("charge")}}); err != nil {
		t.Fatal(err)
	}

	page, err := c.ListApps(t.Context(), ws, AppFilter{}, 1, "")
	if err != nil || len(page.Apps) != 1 || page.Apps[0].Name != "billing" || page.Next == "" {
		t.Fatalf("first page %+v %v", page, err)
	}
	page, err = c.ListApps(t.Context(), ws, AppFilter{}, 1, page.Next)
	if err != nil || len(page.Apps) != 1 || page.Apps[0].Name != "reports" || page.Next != "" || page.Apps[0].Workloads != 1 {
		t.Fatalf("second page %+v %v", page, err)
	}

	paused, err := c.PauseApp(t.Context(), ws, "reports")
	if err != nil || paused.State != apitypes.AppStatePaused {
		t.Fatalf("pause %+v %v", paused, err)
	}
	state := AppPaused
	if page, err := c.ListApps(t.Context(), ws, AppFilter{State: &state}, 10, ""); err != nil || len(page.Apps) != 1 || page.Apps[0].Name != "reports" {
		t.Fatalf("paused apps %+v %v", page, err)
	}
	for term, want := range map[string]int{"ILL": 1, "port": 1, "nope": 0} {
		if page, err := c.ListApps(t.Context(), ws, AppFilter{Search: &term}, 10, ""); err != nil || len(page.Apps) != want {
			t.Fatalf("apps matching %q: %+v %v, want %d", term, page.Apps, err, want)
		}
	}
	if resumed, err := c.ResumeApp(t.Context(), ws, first.App.Id.String()); err != nil || resumed.State != apitypes.AppStateActive {
		t.Fatalf("resume by id %+v %v", resumed, err)
	}

	deleted, err := c.DeleteApp(t.Context(), ws, "reports")
	if err != nil || deleted.State != apitypes.AppStateDeleted {
		t.Fatalf("delete %+v %v", deleted, err)
	}
	if _, err := c.GetApp(t.Context(), ws, "reports"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted app by name %v", err)
	}
	if app, err := c.GetApp(t.Context(), ws, first.App.Id.String()); err != nil || app.State != apitypes.AppStateDeleted {
		t.Fatalf("deleted app by id %+v %v", app, err)
	}
	if _, err := c.PauseApp(t.Context(), ws, first.App.Id.String()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pause of a deleted app %v", err)
	}
	again := deploy(t, c, ws, false, function("summarize"))
	if again.App.Id == first.App.Id || *again.Releases[0].Version != 1 {
		t.Fatalf("redeploy after delete reused app %v at v%d", again.App.Id, *again.Releases[0].Version)
	}
	if _, err := functionRelease(t, c, ws, "summarize"); err != nil {
		t.Fatalf("function of the new app %v", err)
	}
}

func TestAnAppWithNothingDeployedIsListed(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	for app, spec := range map[string]apitypes.WorkloadSpec{
		"audit_d_sbx": pod("box", apitypes.PodKindSandbox),
		"scratch":     function("probe"),
	} {
		if _, err := c.PrepareRelease(t.Context(), ws, app, spec); err != nil {
			t.Fatal(err)
		}
	}
	emptied := deploy(t, c, ws, false, function("summarize"))
	workload, err := c.FindWorkload(t.Context(), ws, WorkloadRef{App: "reports", Kind: apitypes.WorkloadKindFunction, Name: "summarize"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DeleteWorkload(t.Context(), execution.CallerUser, ws, workload); err != nil {
		t.Fatal(err)
	}

	page, err := c.ListApps(t.Context(), ws, AppFilter{}, 10, "")
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, app := range page.Apps {
		listed = append(listed, app.Name)
		if app.Workloads != 0 {
			t.Errorf("%s counts %d deployed workloads, want none", app.Name, app.Workloads)
		}
		if shown, err := c.GetApp(t.Context(), ws, app.Name); err != nil || shown.Id != app.Id {
			t.Errorf("%s is listed as %v and shown as %v (%v)", app.Name, app.Id, shown.Id, err)
		}
	}
	if want := []string{"audit_d_sbx", emptied.App.Name, "scratch"}; !slices.Equal(listed, want) {
		t.Fatalf("listed %v, want %v: an app made by sandboxes, by working-tree runs, or left empty", listed, want)
	}
}

func TestAWorkloadIsListedInTheStateItsAppHoldsItIn(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	deployed := deploy(t, c, ws, false, function("total"), function("count_words"), function("idle"))
	states := func() map[string]apitypes.WorkloadState {
		t.Helper()
		page, err := c.ListWorkloads(t.Context(), ws, WorkloadFilter{}, 10, "")
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]apitypes.WorkloadState{}
		for _, w := range page.Workloads {
			out[w.Name] = w.State
		}
		return out
	}
	idle, err := c.FindWorkload(t.Context(), ws, WorkloadRef{App: "reports", Kind: apitypes.WorkloadKindFunction, Name: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.StopWorkload(t.Context(), execution.CallerUser, ws, idle); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name   string
		change func() (apitypes.App, error)
		want   map[string]apitypes.WorkloadState
	}{
		{"paused", func() (apitypes.App, error) { return c.PauseApp(t.Context(), ws, "reports") }, map[string]apitypes.WorkloadState{
			"total": apitypes.WorkloadStatePaused, "count_words": apitypes.WorkloadStatePaused, "idle": apitypes.WorkloadStateStopped,
		}},
		{"resumed", func() (apitypes.App, error) { return c.ResumeApp(t.Context(), ws, "reports") }, map[string]apitypes.WorkloadState{
			"total": apitypes.WorkloadStateActive, "count_words": apitypes.WorkloadStateActive, "idle": apitypes.WorkloadStateStopped,
		}},
	} {
		if _, err := step.change(); err != nil {
			t.Fatal(err)
		}
		if got := states(); !maps.Equal(got, step.want) {
			t.Fatalf("workloads of a %s app are listed %v, want %v", step.name, got, step.want)
		}
	}
	if _, err := c.DeleteApp(t.Context(), ws, deployed.App.Id.String()); err != nil {
		t.Fatal(err)
	}
	if w, err := c.GetWorkload(t.Context(), ws, idle); err != nil || w.State != apitypes.WorkloadStateDeleted {
		t.Fatalf("a workload of a deleted app reads %s (%v), want deleted", w.State, err)
	}
}

func TestDeploymentStopStartVersionsAndDelete(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	v1 := deploy(t, c, ws, false, function("summarize"))
	deploy(t, c, ws, false, withConcurrency(function("summarize"), 2))
	name := "summarize"
	list, err := c.ListWorkloads(t.Context(), ws, WorkloadFilter{Name: &name}, 10, "")
	if err != nil || len(list.Workloads) != 1 || *list.Workloads[0].Version != 2 {
		t.Fatalf("deployments %+v %v", list, err)
	}
	for _, term := range []string{"MARIZ", "report"} {
		if found, err := c.ListWorkloads(t.Context(), ws, WorkloadFilter{Search: &term}, 10, ""); err != nil || len(found.Workloads) != 1 {
			t.Fatalf("deployments matching %q: %+v %v", term, found, err)
		}
	}
	if found, _ := c.ListWorkloads(t.Context(), ws, WorkloadFilter{Search: &name, App: &name}, 10, ""); len(found.Workloads) != 0 {
		t.Fatalf("search within another app %+v", found)
	}
	id := WorkloadID(list.Workloads[0].Id)

	stopped, err := c.StopWorkload(t.Context(), execution.CallerUser, ws, id)
	if err != nil || stopped.State != apitypes.WorkloadStateStopped {
		t.Fatalf("stop %+v %v", stopped, err)
	}
	one := 1
	started, err := c.StartWorkload(t.Context(), execution.CallerUser, ws, id, &one)
	if err != nil || started.State != apitypes.WorkloadStateActive || *started.ReleaseId != v1.Releases[0].Id {
		t.Fatalf("start on v1 %+v %v", started, err)
	}
	nine := 9
	if _, err := c.StartWorkload(t.Context(), execution.CallerUser, ws, id, &nine); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("start on a missing version %v", err)
	}

	owner := dbtest.One[uuid.UUID](t, pool, "select user_id from workspace_members where workspace_id = $1 and role = 'owner'", uuid.UUID(ws))
	served := function(name)
	served.TimeoutSeconds = new(77)
	preview, err := c.CreatePreview(t.Context(), ws, identity.UserID(owner), "reports", served, 60)
	if err != nil {
		t.Fatal(err)
	}
	if run, err := c.PrepareRelease(t.Context(), ws, "reports", served); err != nil || run.Id == preview.Release || run.Version != nil {
		t.Fatalf("a working-tree run of the preview's definition %+v %v", run, err)
	}
	versions, err := c.ListVersions(t.Context(), ws, id, 1, "")
	if err != nil || len(versions.Versions) != 1 || versions.Versions[0].Version != 2 || versions.Versions[0].Active || versions.Next == "" {
		t.Fatalf("first version page %+v %v", versions, err)
	}
	versions, err = c.ListVersions(t.Context(), ws, id, 1, versions.Next)
	if err != nil || len(versions.Versions) != 1 || versions.Versions[0].ReleaseId != v1.Releases[0].Id || !versions.Versions[0].Active || versions.Next != "" {
		t.Fatalf("second version page %+v %v", versions, err)
	}
	if _, err := c.ListVersions(t.Context(), ws, id, 1, "x"); !errors.Is(err, apitypes.ErrInvalidCursor) {
		t.Fatalf("bad version cursor %v", err)
	}

	deleted, err := c.DeleteWorkload(t.Context(), execution.CallerUser, ws, id)
	if err != nil || deleted.State != apitypes.WorkloadStateDeleted {
		t.Fatalf("delete %+v %v", deleted, err)
	}
	if list, err := c.ListWorkloads(t.Context(), ws, WorkloadFilter{}, 10, ""); err != nil || len(list.Workloads) != 0 {
		t.Fatalf("deployments after delete %+v %v", list, err)
	}
	if _, err := c.StopWorkload(t.Context(), execution.CallerUser, ws, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stop of a deleted deployment %v", err)
	}
	if _, err := c.GetWorkload(t.Context(), ws, WorkloadID(uuid.New())); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown deployment %v", err)
	}
}

func TestPlanDeploymentActions(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	deploy(t, c, ws, false, function("keep"), function("drop"))
	deploy(t, c, ws, false, withConcurrency(function("keep"), 3))
	unbuilt := func(name string) apitypes.WorkloadSpec {
		spec := function(name)
		spec.Source.Sha256 = strings.Repeat("0", 64)
		spec.Image = apitypes.ImageSpec{ImageId: new("img_000000000000000000000000"), PythonVersion: spec.Image.PythonVersion}
		return spec
	}
	req := apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{unbuilt("new"), unbuilt("keep")}}
	plan, err := c.PlanDeployment(t.Context(), ws, "reports", req)
	if err != nil {
		t.Fatal(err)
	}
	want := []apitypes.DeploymentPlanItem{
		{Kind: "function", Name: "keep", Action: apitypes.Redeploy, Versions: 2},
		{Kind: "function", Name: "new", Action: apitypes.Add},
		{Kind: "function", Name: "drop", Action: apitypes.Retain, Versions: 1},
	}
	if len(plan.Items) != len(want) {
		t.Fatalf("plan %+v", plan.Items)
	}
	for n, item := range want {
		if plan.Items[n] != item {
			t.Fatalf("plan item %d %+v, want %+v", n, plan.Items[n], item)
		}
	}
	prune := true
	req.Prune = &prune
	if plan, err := c.PlanDeployment(t.Context(), ws, "reports", req); err != nil || plan.Items[2].Action != apitypes.Remove {
		t.Fatalf("pruning plan %+v %v", plan, err)
	}
	if plan, err := c.PlanDeployment(t.Context(), ws, "fresh", req); err != nil || len(plan.Items) != 2 || plan.Items[0].Action != apitypes.Add {
		t.Fatalf("plan for a new app %+v %v", plan, err)
	}

	account(t, pool, ws, billing.TermsFree, true)
	plan, err = c.PlanDeployment(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{unbuilt("keep"), devbox("box", 1<<30)}})
	if err != nil {
		t.Fatal(err)
	}
	gates := map[string][]apitypes.DeploymentGate{}
	for _, item := range plan.Items {
		for _, r := range pick.Value(item.Refusals) {
			gates[item.Name] = append(gates[item.Name], r.Gate)
		}
	}
	if len(gates) != 1 || !slices.Equal(gates["box"], []apitypes.DeploymentGate{apitypes.DiskMinimum, apitypes.DiskAllowance}) {
		t.Fatalf("plan refusals %v", gates)
	}

	below := unbuilt("nightly")
	below.Volumes = &[]apitypes.VolumeMountSpec{{Name: "a", MountPath: new("/mnt/a")}, {Name: "b", MountPath: new("/mnt/a/b")}}
	if _, err := c.PlanDeployment(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{below}}); apitypes.CodeOf(err) != apitypes.InvalidRequest {
		t.Fatalf("a plan of a definition no deploy accepts: %v", err)
	}
}

func TestPrepareReleaseReusesMatchingDefinitions(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	deployed := deploy(t, c, ws, false, function("summarize"))

	same, err := c.PrepareRelease(t.Context(), ws, "reports", function("summarize"))
	if err != nil || same.Id != deployed.Releases[0].Id || *same.Version != 1 {
		t.Fatalf("unchanged definition %+v %v, want the active release", same, err)
	}
	changed, err := c.PrepareRelease(t.Context(), ws, "reports", withConcurrency(function("summarize"), 2))
	if err != nil || changed.Id == same.Id || changed.Version != nil {
		t.Fatalf("changed definition %+v %v, want a new unversioned release", changed, err)
	}
	again, err := c.PrepareRelease(t.Context(), ws, "reports", withConcurrency(function("summarize"), 2))
	if err != nil || again.Id != changed.Id {
		t.Fatalf("repeated definition %+v %v, want %v", again, err, changed.Id)
	}
	fn, err := functionRelease(t, c, ws, "summarize")
	if err != nil || fn.Id != deployed.Releases[0].Id {
		t.Fatalf("active release after prepare %+v %v", fn, err)
	}
	next := deploy(t, c, ws, false, withConcurrency(function("summarize"), 2))
	if *next.Releases[0].Version != 2 {
		t.Fatalf("deploy after prepare at v%d", *next.Releases[0].Version)
	}

	for name, hold := range map[string]func(*Control, identity.WorkspaceID, WorkloadID) error{
		"stopped workload": func(c *Control, ws identity.WorkspaceID, id WorkloadID) error {
			_, err := c.StopWorkload(t.Context(), execution.CallerUser, ws, id)
			return err
		},
		"paused app": func(c *Control, ws identity.WorkspaceID, _ WorkloadID) error {
			_, err := c.PauseApp(t.Context(), ws, "reports")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool, ws := fixture(t)
			c := NewControl(pool)
			deployed := deploy(t, c, ws, false, function("summarize"))
			id, err := c.FindWorkload(t.Context(), ws, WorkloadRef{App: "reports", Kind: apitypes.WorkloadKindFunction, Name: "summarize"})
			if err != nil {
				t.Fatal(err)
			}
			if err := hold(c, ws, id); err != nil {
				t.Fatal(err)
			}
			release, err := c.PrepareRelease(t.Context(), ws, "reports", function("summarize"))
			if err != nil || release.Id == deployed.Releases[0].Id || release.Version != nil {
				t.Fatalf("prepare %+v %v, want a new unversioned release", release, err)
			}
			if again, err := c.PrepareRelease(t.Context(), ws, "reports", function("summarize")); err != nil || again.Id != release.Id {
				t.Fatalf("second prepare %+v %v, want %v", again, err, release.Id)
			}
		})
	}
}

func TestAVersionWhoseImageWasDeletedCannotStartAgain(t *testing.T) {
	t.Parallel()
	pool, ws := fixture(t)
	c := NewControl(pool)
	spec := function("summarize")
	image := "img_" + strings.Repeat("0", 24)
	spec.Image.ImageId = &image
	spec.Image.Reference = new("own@sha256:" + strings.Repeat("a", 64))
	dbtest.Exec(t, pool, `insert into images (digest, id, dockerfile, python_version, architecture)
		values (sha256('summarize'::bytea), $1, 'FROM x', '3.12', 'amd64')`, image)
	grant := func() {
		dbtest.Exec(t, pool, "insert into workspace_images (workspace_id, image_digest) values ($1, sha256('summarize'::bytea))", uuid.UUID(ws))
	}
	publish := func() {
		dbtest.Exec(t, pool, "update workspace_images set reference = $2, ready_at = now() where workspace_id = $1", uuid.UUID(ws), *spec.Image.Reference)
	}
	grant()
	publish()
	v1 := deploy(t, c, ws, false, spec)
	deploy(t, c, ws, false, function("summarize"))
	id, err := c.FindWorkload(t.Context(), ws, WorkloadRef{App: "reports", Kind: spec.Kind, Name: spec.Name})
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, pool, "delete from workspace_images where workspace_id = $1", uuid.UUID(ws))
	one := 1
	if _, err := c.StartWorkload(t.Context(), execution.CallerUser, ws, id, &one); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("a version whose image the workspace deleted starts: %v", err)
	}
	if _, err := c.Deploy(t.Context(), ws, "reports", apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("deploying after the workspace deleted the resolved image: %v", err)
	}
	if _, err := execution.NewExecution(pool).Submit(t.Context(), execution.SubmitRequest{
		Workspace: ws, App: "reports", Function: spec.Name, Release: &v1.Releases[0].Id,
		Inputs: []execution.TaskInput{{Arguments: nil}},
	}); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("calling a version after its image was deleted: %v", err)
	}
	grant()
	if _, err := c.StartWorkload(t.Context(), execution.CallerUser, ws, id, &one); apitypes.CodeOf(err) != apitypes.Conflict {
		t.Fatalf("resolving the definition alone restored a deleted digest: %v", err)
	}
	publish()
	started, err := c.StartWorkload(t.Context(), execution.CallerUser, ws, id, &one)
	if err != nil || *started.ReleaseId != v1.Releases[0].Id {
		t.Fatalf("a version whose image the workspace holds does not start: %+v %v", started, err)
	}
}

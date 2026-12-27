package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// Deployments operates the workspace's deployed workloads, or one app's when
// App is set. A reference is a workload's id, its name, or its name and a
// version such as "add-v3".
type Deployments struct{ App string }

var versionedName = regexp.MustCompile(`^(.+)-v([1-9][0-9]*)$`)

// List yields the deployed workloads.
func (d Deployments) List(ctx context.Context) iter.Seq2[WorkloadInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"workloads"}, query: query("app", d.App)},
		func(page workloadPage) ([]WorkloadInfo, *string) { return page.Workloads, page.NextCursor })
}

// Get finds a deployed workload. With a version in the reference its Version,
// ReleaseID and DeployedAt are that version's.
func (d Deployments) Get(ctx context.Context, reference string) (WorkloadInfo, error) {
	c, found, version, err := d.resolve(ctx, reference)
	if err != nil || version == 0 {
		return found, err
	}
	release, err := c.releaseOf(ctx, found, version, reference)
	found.Version, found.ReleaseID, found.DeployedAt = &version, &release.ID, &release.CreatedAt
	return found, err
}

func (c platform) releaseOf(ctx context.Context, found WorkloadInfo, version int, reference string) (api.Release, error) {
	detail, err := fetch[api.WorkloadDetail](ctx, c, apiRequest{
		method: http.MethodGet, path: workloadPath(found), query: query("version", strconv.Itoa(version)),
	})
	if hasCode(err, CodeNotFound) {
		err = &DeploymentNotFoundError{Reference: reference}
	}
	return detail.Release, err
}

func (d Deployments) resolve(ctx context.Context, reference string) (platform, WorkloadInfo, int, error) {
	c, err := connect(ctx)
	if err != nil {
		return c, WorkloadInfo{}, 0, err
	}
	found, version, err := d.find(ctx, c, reference)
	return c, found, version, err
}

func (d Deployments) find(ctx context.Context, c platform, reference string) (WorkloadInfo, int, error) {
	if _, err := uuid.Parse(reference); err == nil {
		found, err := d.lookup(ctx, c, "id", reference)
		return found, 0, err
	}
	found, err := d.lookup(ctx, c, "name", reference)
	versioned := versionedName.FindStringSubmatch(reference)
	if _, missing := errors.AsType[*DeploymentNotFoundError](err); !missing || versioned == nil {
		return found, 0, err
	}
	version, err := strconv.Atoi(versioned[2])
	if err != nil {
		return WorkloadInfo{}, 0, &DeploymentNotFoundError{Reference: reference}
	}
	found, err = d.lookup(ctx, c, "name", versioned[1])
	return found, version, err
}

func (d Deployments) lookup(ctx context.Context, c platform, by, value string) (WorkloadInfo, error) {
	page, err := fetch[workloadPage](ctx, c, apiRequest{
		method: http.MethodGet, path: []string{"workloads"}, query: query("app", d.App, by, value),
	})
	if err != nil {
		return WorkloadInfo{}, err
	}
	switch len(page.Workloads) {
	case 0:
		return WorkloadInfo{}, &DeploymentNotFoundError{Reference: value}
	case 1:
		return page.Workloads[0], nil
	}
	ambiguous := &AmbiguousDeploymentError{Name: value}
	for _, found := range page.Workloads {
		ambiguous.Apps = append(ambiguous.Apps, found.App)
	}
	slices.Sort(ambiguous.Apps)
	return WorkloadInfo{}, ambiguous
}

func workloadPath(found WorkloadInfo, operation ...string) []string {
	return append([]string{"apps", found.App, "workloads", string(found.Kind), found.Name}, operation...)
}

func (d Deployments) active(ctx context.Context, reference string) (platform, WorkloadInfo, error) {
	c, found, version, err := d.resolve(ctx, reference)
	if err == nil && version != 0 && (found.Version == nil || *found.Version != version) {
		err = fmt.Errorf("version %d of %s is not active; use the name alone for the active version", version, found.Name)
	}
	return c, found, err
}

// Stop ends the workload's containers and keeps its versions.
func (d Deployments) Stop(ctx context.Context, reference string) (WorkloadInfo, error) {
	c, found, err := d.active(ctx, reference)
	if err != nil {
		return WorkloadInfo{}, err
	}
	return fetch[WorkloadInfo](ctx, c, apiRequest{method: http.MethodPost, path: workloadPath(found, "stop")})
}

// Start runs a stopped workload again, making the version the reference names
// the active one.
func (d Deployments) Start(ctx context.Context, reference string) (WorkloadInfo, error) {
	c, found, version, err := d.resolve(ctx, reference)
	if err != nil {
		return WorkloadInfo{}, err
	}
	var request api.StartWorkloadRequest
	if version != 0 {
		request.Version = &version
	}
	return fetch[WorkloadInfo](ctx, c, apiRequest{method: http.MethodPost, path: workloadPath(found, "start"), body: request})
}

// Scale holds the workload at a number of containers until the next Scale.
func (d Deployments) Scale(ctx context.Context, reference string, containers int) (WorkloadInfo, error) {
	c, found, err := d.active(ctx, reference)
	if err != nil {
		return WorkloadInfo{}, err
	}
	return fetch[WorkloadInfo](ctx, c, apiRequest{
		method: http.MethodPost, path: workloadPath(found, "scale"), body: api.ScaleRequest{Containers: containers},
	})
}

// Delete removes the workload and every version of it.
func (d Deployments) Delete(ctx context.Context, reference string) (WorkloadInfo, error) {
	c, found, version, err := d.resolve(ctx, reference)
	if err != nil {
		return WorkloadInfo{}, err
	}
	if version != 0 {
		return WorkloadInfo{}, fmt.Errorf("%s names one version; delete %s to remove every version", reference, found.Name)
	}
	return fetch[WorkloadInfo](ctx, c, apiRequest{method: http.MethodDelete, path: workloadPath(found)})
}

// Submit calls a deployed function, the version the reference names or the
// active one, and returns its task without waiting. The arguments are an Args,
// a Positional or a struct as Lookup takes.
func (d Deployments) Submit(ctx context.Context, reference string, args any) (*Task, error) {
	c, found, version, err := d.resolve(ctx, reference)
	if err != nil {
		return nil, err
	}
	to := caller{conn: c, app: found.App, name: found.Name, parent: parentTask(ctx)}
	if version != 0 {
		release, err := c.releaseOf(ctx, found, version, reference)
		if err != nil {
			return nil, err
		}
		to.release = &release.ID
	}
	task, err := to.submitOne(ctx, args)
	if err != nil {
		return nil, err
	}
	return &Task{ref: task}, nil
}

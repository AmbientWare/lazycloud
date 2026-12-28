package control

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/rootdisk"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/storage"
)

// RefusedError refuses a deploy before it changes anything, with every
// reason its workloads would fail once deployed.
type RefusedError struct {
	Refusals []apitypes.DeploymentRefusal
}

func (e *RefusedError) Error() string {
	lines := make([]string, len(e.Refusals))
	for n, r := range e.Refusals {
		lines[n] = fmt.Sprintf("%s: %s; %s", r.Label, r.Message, r.Remedy)
	}
	return "the deploy is refused: " + strings.Join(lines, "; ")
}

func planned(spec apitypes.WorkloadSpec) apitypes.DeploymentPlanWorkload {
	w := apitypes.DeploymentPlanWorkload{
		Kind: spec.Kind, Name: spec.Name, Resources: &spec.Resources, Autoscaler: spec.Autoscaler,
		Placement: spec.Placement, Disks: spec.Disks, Secrets: spec.Secrets,
	}
	if spec.Pod != nil {
		w.PodKind = &spec.Pod.Kind
	}
	return w
}

func refusals(ctx context.Context, db DBTX, workspace uuid.UUID, app string, prune bool, workloads []apitypes.DeploymentPlanWorkload) (out []apitypes.DeploymentRefusal, growingDisks []string, err error) {
	replacing := billing.Replacing{App: app, Prune: prune}
	for _, w := range workloads {
		replacing.Workloads = append(replacing.Workloads, billing.WorkloadKey{Kind: string(w.Kind), Name: w.Name})
	}
	allowance, err := billing.ReadAllowance(ctx, db, workspace, replacing)
	if err != nil {
		return nil, nil, err
	}
	add := func(w apitypes.DeploymentPlanWorkload, gate apitypes.DeploymentGate, message, remedy string) {
		out = append(out, apitypes.DeploymentRefusal{Kind: w.Kind, Name: w.Name, Label: workloadLabel(w), Gate: gate, Message: message, Remedy: remedy})
	}
	floors := make([]billing.WarmFloors, len(workloads))
	var floor billing.WarmFloors
	declared := map[string]int64{}
	var named []string
	for n, w := range workloads {
		d := billing.DeclaredBy(w.Resources, w.Placement, w.Autoscaler)
		for _, r := range allowance.Refusals(d) {
			add(w, r.Gate, r.Message, r.Remedy)
		}
		floors[n] = d.WarmFloors()
		floor = floor.Add(floors[n])
		for _, d := range disksOf(w) {
			declared[d.Name] = max(declared[d.Name], d.SizeBytes)
			if devbox := w.PodKind != nil && *w.PodKind == apitypes.PodKindDevbox; devbox && d.MountPath == rootMountPath && d.SizeBytes < rootdisk.MinBytes {
				add(w, apitypes.DiskMinimum,
					fmt.Sprintf("the root disk %s is %s GiB, below the %s GiB a devbox needs", d.Name, rootdisk.GiB(d.SizeBytes), rootdisk.GiB(rootdisk.MinBytes)),
					fmt.Sprintf("set root_disk to at least %s GiB", rootdisk.GiB(rootdisk.MinBytes)))
			}
		}
		if w.Secrets != nil {
			named = append(named, *w.Secrets...)
		}
	}
	refused := allowance.FloorRefusals(floor)
	for n, w := range workloads {
		for p, r := range refused {
			if r != nil && floors[n][p] > 0 {
				add(w, r.Gate, r.Message, r.Remedy)
			}
		}
	}
	if len(declared) > 0 {
		growth, err := storage.DeclaredDiskGrowth(ctx, db, workspace, declared)
		if err != nil {
			return nil, nil, err
		}
		growingDisks = growth.Growing
		if r := allowance.DiskRefusal(growth.TotalBytes); r != nil && len(growth.Growing) > 0 {
			for _, w := range workloads {
				if slices.ContainsFunc(disksOf(w), func(d apitypes.DiskMountSpec) bool { return slices.Contains(growth.Growing, d.Name) }) {
					add(w, r.Gate, r.Message, r.Remedy)
				}
			}
		}
	}
	slices.Sort(named)
	missing, err := secrets.Missing(ctx, db, workspace, slices.Compact(named))
	if err != nil {
		return nil, nil, err
	}
	for _, w := range workloads {
		var lacks []string
		if w.Secrets != nil {
			lacks = slices.DeleteFunc(slices.Clone(*w.Secrets), func(name string) bool { return !slices.Contains(missing, name) })
		}
		if len(lacks) > 0 {
			remedies := make([]string, len(lacks))
			for i, name := range lacks {
				remedies[i] = fmt.Sprintf("run `lazycloud secret create %s VALUE`", name)
				if secrets.OfDatabase(name) {
					remedies[i] = "list the database of " + name + " in the workload's databases"
				}
			}
			add(w, apitypes.MissingSecrets, "the workspace has no secret named "+strings.Join(lacks, ", "), strings.Join(remedies, "; "))
		}
	}
	slices.SortStableFunc(out, byWorkload)
	return out, growingDisks, nil
}

func checkDeploy(ctx context.Context, db DBTX, workspace uuid.UUID, app string, prune bool, specs []apitypes.WorkloadSpec) error {
	workloads := make([]apitypes.DeploymentPlanWorkload, len(specs))
	for n, spec := range specs {
		workloads[n] = planned(spec)
	}
	refused, growingDisks, err := refusals(ctx, db, workspace, app, prune, workloads)
	if err != nil {
		return err
	}
	sized, err := imageRefusals(ctx, db, workspace, specs, growingDisks)
	if err != nil {
		return err
	}
	if refused = append(refused, sized...); len(refused) > 0 {
		slices.SortStableFunc(refused, byWorkload)
		return &RefusedError{Refusals: refused}
	}
	return nil
}

func withoutDatabaseSecrets(workloads []apitypes.DeploymentPlanWorkload) []apitypes.DeploymentPlanWorkload {
	out := slices.Clone(workloads)
	for n, w := range out {
		if w.Secrets != nil {
			own := slices.DeleteFunc(slices.Clone(*w.Secrets), secrets.OfDatabase)
			out[n].Secrets = &own
		}
	}
	return out
}

func byWorkload(a, b apitypes.DeploymentRefusal) int {
	return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name))
}

func imageRefusals(ctx context.Context, db DBTX, workspace uuid.UUID, specs []apitypes.WorkloadSpec, growingDisks []string) ([]apitypes.DeploymentRefusal, error) {
	var out []apitypes.DeploymentRefusal
	for _, spec := range specs {
		root := rootDisk(spec)
		if root == nil || spec.Image.ImageId == nil || !slices.Contains(growingDisks, root.Name) {
			continue
		}
		unpacked, ok, err := images.UnpackedBytes(ctx, db, workspace, *spec.Image.ImageId)
		if err != nil {
			return nil, err
		}
		need := rootdisk.Needed(unpacked)
		if !ok || root.SizeBytes >= need {
			continue
		}
		out = append(out, apitypes.DeploymentRefusal{
			Kind: spec.Kind, Name: spec.Name, Label: labelled(spec), Gate: apitypes.DiskImage,
			Message: fmt.Sprintf("the root disk %s of %s GiB is too small for its image's unpacked root of up to %s GiB",
				root.Name, rootdisk.GiB(root.SizeBytes), rootdisk.GiB(unpacked)),
			Remedy: fmt.Sprintf("set root_disk to at least %s GiB", rootdisk.GiB(need)),
		})
	}
	return out, nil
}

const rootMountPath = "/"

func rootDisk(spec apitypes.WorkloadSpec) *apitypes.DiskMountSpec {
	if spec.Pod == nil || spec.Pod.Kind != apitypes.PodKindDevbox {
		return nil
	}
	return rootMount(spec.Disks)
}

func rootMount(disks *[]apitypes.DiskMountSpec) *apitypes.DiskMountSpec {
	if disks == nil {
		return nil
	}
	for n, d := range *disks {
		if d.MountPath == rootMountPath {
			return &(*disks)[n]
		}
	}
	return nil
}

func disksOf(w apitypes.DeploymentPlanWorkload) []apitypes.DiskMountSpec {
	if w.Disks == nil {
		return nil
	}
	return *w.Disks
}

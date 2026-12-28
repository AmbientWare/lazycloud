package main

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/AmbientWare/lazycloud-go"
)

var laptop = map[string]func(context.Context) any{
	"calls": func(ctx context.Context) any {
		must(speak.Remote(ctx, text{Text: "home"}))
		return map[string]any{
			"local":  lazycloud.IsLocal(),
			"remote": must(add.Remote(ctx, addition{A: 20, B: 22})),
			"mapped": all(add.Map(ctx, []addition{{A: 1, B: 1}, {A: 2, B: 2}})),
		}
	},
	"release": func(ctx context.Context) any {
		prepared := must(step.Prepare(ctx))
		var plan [][]any
		for _, item := range must(released.Plan(ctx, lazycloud.DeployOptions{})).Items {
			plan = append(plan, []any{item.Name, item.Action})
		}
		var deployed []string
		for _, release := range must(released.Deploy(ctx, lazycloud.DeployOptions{})).Releases {
			deployed = append(deployed, release.Name)
		}
		return map[string]any{
			"prepared": prepared != "", "plan": plan, "deployed": deployed,
			"version": must(lazycloud.Workloads{App: "conformance_release"}.Get(ctx, "add")).Version,
		}
	},
	"lacking": func(ctx context.Context) any {
		var planned []lazycloud.RefusalGate
		for _, refusal := range must(released.Plan(ctx, lazycloud.DeployOptions{})).Items[0].Refusals {
			planned = append(planned, refusal.Gate)
		}
		_, err := released.Deploy(ctx, lazycloud.DeployOptions{})
		return map[string]any{"planned": planned, "refused": isA[*lazycloud.DeploymentRefusedError](err)}
	},
	"versions": func(ctx context.Context) any {
		workloads := lazycloud.Workloads{App: "conformance"}
		get := func(reference string) lazycloud.WorkloadInfo { return must(workloads.Get(ctx, reference)) }
		refused := func(_ any, err error) string { return refusal(err) }
		first := get("spare")
		must(spare.Deploy(ctx, lazycloud.WorkloadDeployOptions{}))
		second := get("spare")
		call := must(must(workloads.Submit(ctx, "spare-v1", lazycloud.Args{})).Info(ctx))
		_, unknown := workloads.Get(ctx, "spare-v9")
		_, nobody := workloads.Get(ctx, "nobody")
		_, uncalled := workloads.Submit(ctx, "spare-v9", lazycloud.Args{})
		_, shared := lazycloud.Workloads{}.Get(ctx, "add")
		seen := map[string]any{
			"got":      []any{first.Name, first.Kind, first.Version},
			"by_id":    must(lazycloud.Workloads{}.Get(ctx, first.ID)).Name,
			"deployed": []any{second.Version, get("spare-v1").Version},
			"called":   []any{call.Version, call.ReleaseID == *first.ReleaseID},
			"unknown": []bool{
				isA[*lazycloud.WorkloadNotFoundError](unknown), isA[*lazycloud.WorkloadNotFoundError](nobody),
				isA[*lazycloud.WorkloadNotFoundError](uncalled),
			},
			"in_two_apps": isA[*lazycloud.AmbiguousWorkloadError](shared),
			"one_version": []string{
				refused(workloads.Stop(ctx, "spare-v1")), refused(workloads.Delete(ctx, "spare-v1")), refused(workloads.Delete(ctx, "spare-v2")),
			},
			"unchanged": []any{get("spare").State, get("spare").Version},
			"stopped":   must(workloads.Stop(ctx, "spare-v2")).State,
			"started":   []any{must(workloads.Start(ctx, "spare-v1")).State, get("spare").Version},
		}
		must(workloads.Delete(ctx, "spare"))
		seen["left"] = []bool{deployed(ctx, "add"), deployed(ctx, "spare")}
		return seen
	},
	"cancelled": func(ctx context.Context) any {
		call := must(waitForever.Spawn(ctx, lazycloud.None{}))
		must(call.Cancel(ctx))
		err := must(call.Wait(ctx)).Err()
		_, requesting := find.Request(ctx, search{Tags: []string{}, Untyped: &[]any{call}})
		return map[string]any{"ok": err == nil, "says_so": err != nil && strings.Contains(err.Error(), "cancelled"), "requested_with": refusal(requesting)}
	},
	"forever": func(ctx context.Context) any { return must(waitForever.Remote(ctx, lazycloud.None{})) },
	"crowd":   func(ctx context.Context) any { return all(waitForever.Map(ctx, make([]lazycloud.None, 2))) },
	"stopped": func(ctx context.Context) any {
		container := lazycloud.Container{ID: string(must(closing.Request(ctx, lazycloud.None{})).Body)}
		must(container.Attach(ctx, lazycloud.AttachOptions{}))
		return orNull(endings.Get(ctx, container.ID))
	},
	"previewed": func(ctx context.Context) any {
		return string(must(greet.Request(ctx, greeted{Name: "eve", Times: 1})).Body)
	},
	"unsure": func(ctx context.Context) any {
		_, err := add.Spawn(ctx, addition{A: 1, B: 1})
		call := must(add.Spawn(ctx, addition{A: 1, B: 1}))
		ran := must(call.Cancel(ctx)).ReleaseID
		return map[string]any{"failed": refusal(err), "next": ran == os.Getenv("CONFORMANCE_PREVIEW")}
	},
	"synced": func(ctx context.Context) any {
		_, err := lazycloud.Container{ID: os.Args[2]}.Attach(ctx, lazycloud.AttachOptions{SyncDir: os.Args[3]})
		return err == nil
	},
	"requests": func(ctx context.Context) any {
		answer := must(greet.Request(ctx, greeted{Name: "ada", Times: 2}))
		deployed := must(edition.Deploy(ctx, lazycloud.WorkloadDeployOptions{})).Releases[0]
		latest := must(edition.Request(ctx, lazycloud.None{}, lazycloud.Target{Via: lazycloud.ViaDeployed, Version: *deployed.Version}))
		first := must(edition.Request(ctx, lazycloud.None{}, lazycloud.Target{Via: lazycloud.ViaDeployed, Version: 1}))
		page := must(site.Request(ctx, lazycloud.WebRequest{Method: http.MethodGet, Path: "/about"}))
		return map[string]any{
			"endpoint": []any{answer.StatusCode, string(answer.Body)},
			"versions": []string{string(latest.Body), string(first.Body)},
			"web":      []any{page.StatusCode, string(page.Body)},
		}
	},
	"secrets": func(ctx context.Context) any {
		secret := lazycloud.Secret{Name: "LAPTOP_SECRET"}
		check(secret.Create(ctx, "one"))
		repeated := refusal(secret.Create(ctx, "again"))
		values := []string{must(secret.Get(ctx))}
		check(secret.Update(ctx, "two"))
		values = append(values, must(secret.Get(ctx)))
		check(secret.Set(ctx, "three"))
		values = append(values, must(secret.Get(ctx)))
		check(secret.Delete(ctx))
		_, err := secret.Get(ctx)
		return map[string]any{"values": values, "repeated": repeated, "deleted": refusal(err)}
	},
	"scaling": func(ctx context.Context) any {
		paused := must(held.Stop(ctx))
		resumed := must(held.Start(ctx, 0))
		scaled := must(held.Scale(ctx, 2))
		must(held.Delete(ctx))
		return map[string]any{
			"paused": paused.State, "resumed": resumed.State, "scaled": scaled.Scaling.MinContainers, "deleted": !deployed(ctx, "held"),
		}
	},
	"sandboxes": func(ctx context.Context) any {
		box := must(scratch.Create(ctx, lazycloud.SandboxRun{}))
		defer func() { check(box.Stop(context.WithoutCancel(ctx))) }()
		blocked := must(box.SetNetwork(ctx, lazycloud.Network{BlockNetwork: true}))
		opened := must(box.SetNetwork(ctx, lazycloud.Network{}))
		check(box.SetKeepWarm(ctx, 10*time.Minute))
		idle := []any{refusal(box.SetKeepWarm(ctx, 0)), refusal(box.SetKeepWarm(ctx, -5*time.Second))}
		listed := slices.ContainsFunc(all(lazycloud.Sandboxes(ctx, "conformance")),
			func(info lazycloud.SandboxInfo) bool { return info.ID == box.ID })
		return map[string]any{
			"blocked": []bool{blocked.BlockNetwork, opened.BlockNetwork, must(box.Network(ctx)).BlockNetwork},
			"listed":  listed,
			"idle":    idle,
			"counted": must(lazycloud.GetSandboxStats(ctx, "conformance")).Concurrent >= 1,
		}
	},
	"snapshots": func(ctx context.Context) any {
		box := must(scratch.Create(ctx, lazycloud.SandboxRun{}))
		defer func() { check(box.Stop(context.WithoutCancel(ctx))) }()
		check(box.Files.Write(ctx, "kept.txt", []byte("kept"), 0))
		snapshot := must(box.Snapshot(ctx))
		// Saving an image takes as long as it is large.
		must(box.Run(ctx, lazycloud.SandboxCommand{Command: []string{"rm", "-rf", "/opt/runtime-python"}}))
		saved := must(box.CreateImage(ctx))
		check(os.Setenv(savedImage, saved))
		copied := must(replica.Create(ctx, lazycloud.SandboxRun{}))
		inImage := string(must(copied.Files.Read(ctx, "kept.txt")))
		check(copied.Stop(ctx))
		restored := must(scratch.CreateFromSnapshot(ctx, snapshot, 0))
		kept := string(must(restored.Files.Read(ctx, "kept.txt")))
		check(restored.Stop(ctx))
		check(lazycloud.DeleteSnapshot(ctx, snapshot))
		return map[string]any{"image": inImage, "snapshot": kept, "new": restored.ID != box.ID}
	},
	"artifacts": func(ctx context.Context) any {
		folder := filepath.Join(must(os.MkdirTemp("", "")), "plots")
		check(os.MkdirAll(filepath.Join(folder, "sub"), 0o755))
		script, elsewhere, modified := filepath.Join(folder, "sub", "run.sh"), folder+"-weights", time.Unix(1580702706, 0)
		for file, content := range map[string]string{script: "echo", elsewhere: "heavy"} {
			check(os.WriteFile(file, []byte(content), 0o700))
			check(os.Chtimes(file, modified, modified))
		}
		for name, target := range map[string]string{"latest": "sub/run.sh", "model": elsewhere, "gone": "removed"} {
			check(os.Symlink(target, filepath.Join(folder, name)))
		}
		saved := must(lazycloud.Artifact{Path: folder}.Save(ctx))
		members := map[string]any{}
		for _, file := range must(zip.OpenReader(saved.Path)).File {
			content := must(io.ReadAll(must(file.Open())))
			members[file.Name] = []any{string(content), file.Mode().Perm(), file.Modified.Equal(modified)}
		}
		_, err := saved.PublicURL(ctx, time.Minute)
		return map[string]any{"name": filepath.Base(saved.Path), "members": members, "id": saved.ID, "public": err == nil}
	},
	"docker": func(ctx context.Context) any {
		box := must(lazycloud.ConnectSandbox(ctx, os.Args[2], 0))
		docker := box.Docker
		stack, elsewhere := docker.Compose("", ""), docker.Compose("dev.yml", "/srv")
		must(docker.Images(ctx))
		must(docker.Run(ctx, lazycloud.DockerRun{
			Image: "nginx", Command: []string{"serve", "a b"}, Name: "web", Detach: true, Remove: true, CWD: "/srv",
			Ports: map[string]string{"127.0.0.1:53": "53/udp", "8080": "80"}, Env: map[string]string{"A": "x=1", "B": "2"},
			Volumes: map[string]string{"/data": "/d:ro"},
		}))
		must(docker.Run(ctx, lazycloud.DockerRun{Image: "nginx"}))
		must(docker.Build(ctx, lazycloud.DockerBuild{Tag: "app", Context: "web", Dockerfile: "web/Dockerfile", BuildArgs: map[string]string{"V": "1"}}))
		must(docker.Build(ctx, lazycloud.DockerBuild{Tag: "app"}))
		must(docker.Pull(ctx, "nginx"))
		must(docker.Push(ctx, "nginx"))
		must(docker.Tag(ctx, "a", "b"))
		must(docker.Ps(ctx, false))
		must(docker.Ps(ctx, true))
		must(docker.Logs(ctx, "web"))
		must(docker.Exec(ctx, "web", "ls", "-l"))
		must(docker.Stop(ctx, "a", "b"))
		must(docker.Rm(ctx, true, "a", "b"))
		must(docker.Rmi(ctx, false, "a"))
		must(docker.VolumeCreate(ctx, "v"))
		must(docker.VolumeLs(ctx))
		must(docker.VolumeRm(ctx, "v", "w"))
		must(stack.Up(ctx, lazycloud.ComposeUp{}))
		services := must(stack.Services(ctx))
		must(elsewhere.Up(ctx, lazycloud.ComposeUp{Attach: true, Build: true}))
		must(elsewhere.Services(ctx))
		must(stack.Down(ctx, lazycloud.ComposeDown{Volumes: true, RemoveOrphans: true}))
		must(stack.Logs(ctx, lazycloud.ComposeLogs{Service: "web", Tail: new(0)}))
		must(elsewhere.FollowLogs(ctx, lazycloud.ComposeLogs{}))
		must(stack.Ps(ctx))
		must(stack.Build(ctx, lazycloud.ComposeBuild{NoCache: true, Pull: true}))
		must(box.RunCode(ctx, lazycloud.SandboxCode{Code: "print(1)", CWD: "/srv", Env: map[string]string{"A": "1"}}))
		return services
	},
	"refusals": func(ctx context.Context) any {
		box := must(lazycloud.ConnectSandbox(ctx, os.Args[2], 0))
		ran := must(box.Start(ctx, lazycloud.SandboxCommand{Command: []string{"true"}}))
		ended := []int{*must(ran.Wait(ctx)).ExitCode, *must(ran.Info(ctx)).ExitCode, *must(ran.Wait(ctx)).ExitCode}
		large := filepath.Join(must(os.MkdirTemp("", "")), "model.pt")
		check(os.WriteFile(large, nil, 0o600))
		check(os.Truncate(large, 64<<20+1))
		uploaded := box.Files.Upload(ctx, large, "models/model.pt")
		_, downloaded := box.Files.Read(ctx, "models/model.pt")
		_, docker := box.Docker.Images(ctx)
		_, stopped := lazycloud.ConnectSandbox(ctx, os.Args[3], 0)
		return map[string]any{
			"ended": ended, "refused": []string{refusal(uploaded), refusal(downloaded)},
			"said": []string{uploaded.Error(), downloaded.Error(), docker.Error(), stopped.Error()},
		}
	},
	"saves": func(ctx context.Context) any {
		box := must(lazycloud.ConnectSandbox(ctx, os.Args[2], 0))
		saved := []string{must(box.Snapshot(ctx)), must(box.CreateImage(ctx))}
		_, snapshot := box.Snapshot(ctx)
		_, image := box.CreateImage(ctx)
		return map[string]any{
			"saved": saved, "refused": []string{refusal(snapshot), refusal(image)}, "said": []string{snapshot.Error(), image.Error()},
		}
	},
	"images": func(ctx context.Context) any {
		_, outside := (&lazycloud.Image{Include: []string{"../python/*"}}).Verify(ctx)
		_, err := (&lazycloud.Image{Base: "not a reference"}).Build(ctx)
		failure, _ := errors.AsType[*lazycloud.ImageBuildError](err)
		_, err = (&lazycloud.Image{ID: "img_" + strings.Repeat("0", 24)}).Build(ctx)
		_, unknown := errors.AsType[*lazycloud.ImageBuildError](err)
		return map[string]any{
			"with_files": must((&lazycloud.Image{Include: []string{"app.*"}}).Verify(ctx)).Valid,
			"outside":    refusal(outside), "built": failure == nil, "why": failure != nil && failure.Reason != "", "unknown": unknown,
		}
	},
	"context": func(ctx context.Context) any {
		folder := must(os.MkdirTemp("", ""))
		check(os.Mkdir(filepath.Join(folder, "notes"), 0o755))
		for name, content := range map[string]string{
			"Dockerfile": "FROM busybox\nCOPY . /files\n", "run.sh": strings.Repeat("echo again\n", 1000),
			"notes/a.txt": "alpha", "notes/ü.txt": "umlaut", "notes-1.txt": "",
		} {
			check(os.WriteFile(filepath.Join(folder, name), []byte(content), 0o600))
			check(os.Chmod(filepath.Join(folder, name), 0o644))
		}
		check(os.Chmod(filepath.Join(folder, "run.sh"), 0o755))
		return must((&lazycloud.Image{Dockerfile: filepath.Join(folder, "Dockerfile")}).Verify(ctx)).Valid
	},
	"disks": func(ctx context.Context) any {
		disk := lazycloud.Disk{Name: "laptop-disk"}
		names := func() []string {
			found := []string{}
			for _, info := range all(lazycloud.Disks(ctx)) {
				found = append(found, info.Name)
			}
			return found
		}
		listed := names()
		check(disk.Delete(ctx))
		return map[string]any{"listed": listed, "left": names(), "again": refusal(disk.Delete(ctx))}
	},
	"volumes": func(ctx context.Context) any {
		made := []string{"laptop-files-1", "laptop-files-2"}
		for _, name := range made {
			must(lazycloud.Volume{Name: name}.Create(ctx))
		}
		listed := func() []string {
			found := []string{}
			for _, info := range all(lazycloud.Volumes(ctx)) {
				if slices.Contains(made, info.Name) {
					found = append(found, info.Name)
				}
			}
			slices.Sort(found)
			return found
		}
		created := listed()
		for _, name := range made {
			check(lazycloud.Volume{Name: name}.Delete(ctx))
		}
		return [][]string{created, listed()}
	},
	"databases": func(ctx context.Context) any {
		orders := lazycloud.Postgres{Name: "laptop-orders", Disk: "20Gi"}
		_, unknown := orders.Info(ctx)
		made := must(orders.Create(ctx))
		_, engine := lazycloud.Valkey{Name: "laptop-orders"}.Info(ctx)
		must(orders.CreateCredential(ctx, "reader", lazycloud.ReadOnly))
		credentials := func() [][]any {
			var found [][]any
			for _, credential := range all(orders.Credentials(ctx)) {
				found = append(found, []any{credential.Name, credential.Access})
			}
			return found
		}
		shared := credentials()
		rotated := must(orders.RotateCredential(ctx, "reader")).Credential.Name
		check(orders.DeleteCredential(ctx, "reader"))
		nothing := uuid.New().String()
		_, unsaved := orders.Backup(ctx)
		_, unrestored := lazycloud.Postgres{Name: "copy"}.Restore(ctx, nothing)
		stopped := must(orders.Stop(ctx))
		_, waited := orders.Wait(ctx)
		seen := map[string]any{
			"available": must(lazycloud.GetDatabaseOptions(ctx)).Available,
			"unknown":   isA[*lazycloud.DatabaseNotFoundError](unknown),
			"made":      []any{made.Engine, made.Status.Phase, made.Disk.SizeGib},
			"again":     must(orders.Create(ctx)).ID == made.ID,
			"engine":    refusal(engine),
			"listed": slices.ContainsFunc(all(lazycloud.Databases(ctx)),
				func(info lazycloud.DatabaseInfo) bool { return info.ID == made.ID }),
			"credentials": []any{shared, rotated, credentials()},
			"logged":      len(all(orders.Logs(ctx, lazycloud.LogQuery{}))),
			"backups": []any{
				refusal(unsaved), len(all(orders.Backups(ctx))), refusal(unrestored), refusal(lazycloud.DeleteDatabaseBackup(ctx, nothing)),
			},
			"stopped": []any{stopped.Status.Phase == lazycloud.DatabaseStopping || stopped.Status.Phase == lazycloud.DatabaseStopped, isA[*lazycloud.DatabaseNotReadyError](waited)},
			"started": must(orders.Start(ctx)).Status.Phase,
			"grown":   must(orders.Update(ctx, lazycloud.DatabaseChange{Disk: new("30Gi")})).Disk.TargetGib,
		}
		must(orders.Delete(ctx, false))
		_, gone := orders.Info(ctx)
		seen["deleted"] = isA[*lazycloud.DatabaseNotFoundError](gone)
		return seen
	},
}

func deployed(ctx context.Context, name string) bool {
	return slices.ContainsFunc(all(lazycloud.Workloads{App: "conformance"}.List(ctx)),
		func(info lazycloud.WorkloadInfo) bool { return info.Name == name })
}

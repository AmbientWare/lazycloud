package main

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/AmbientWare/lazycloud-go"
)

// laptop is what the program does outside a container, one part per run.
var laptop = map[string]func(context.Context) any{
	"calls": func(ctx context.Context) any {
		return map[string]any{
			"local":  lazycloud.IsLocal(),
			"remote": must(add.Remote(ctx, addition{A: 20, B: 22})),
			"spoken": must(must(speak.Spawn(ctx, text{Text: "home"})).Wait(ctx)).Err() == nil,
		}
	},
	"requests": func(ctx context.Context) any {
		answer := must(greet.Request(ctx, greeted{Name: "ada", Times: 2}))
		first := must(greet.Request(ctx, greeted{Name: "you", Times: 1}, lazycloud.Target{Via: lazycloud.ViaDeployed, Version: 1}))
		page := must(site.Request(ctx, lazycloud.WebRequest{Method: http.MethodGet, Path: "/about"}))
		return map[string]any{
			"endpoint": []any{answer.StatusCode, string(answer.Body)},
			"version":  []any{first.StatusCode, string(first.Body)},
			"web":      []any{page.StatusCode, string(page.Body)},
		}
	},
	"secrets": func(ctx context.Context) any {
		secret := lazycloud.Secret{Name: "LAPTOP_SECRET"}
		check(secret.Create(ctx, "one"))
		repeated := "allowed"
		if secret.Create(ctx, "again") != nil {
			repeated = "refused"
		}
		values := []string{must(secret.Get(ctx))}
		check(secret.Update(ctx, "two"))
		values = append(values, must(secret.Get(ctx)))
		check(secret.Set(ctx, "three"))
		values = append(values, must(secret.Get(ctx)))
		check(secret.Delete(ctx))
		_, err := secret.Get(ctx)
		return map[string]any{"values": values, "repeated": repeated, "deleted": err != nil}
	},
	"scaling": func(ctx context.Context) any {
		paused := must(held.Pause(ctx))
		resumed := must(held.Resume(ctx, 0))
		scaled := must(held.Scale(ctx, 2))
		must(held.Delete(ctx))
		return map[string]any{
			"paused": paused.State, "resumed": resumed.State, "scaled": scaled.Scaling.MinContainers, "deleted": !deployed(ctx, "held"),
		}
	},
	"sandboxes": func(ctx context.Context) any {
		box := must(scratch.Create(ctx))
		defer func() { check(box.Terminate(context.WithoutCancel(ctx))) }()
		blocked := must(box.SetNetwork(ctx, lazycloud.Network{BlockNetwork: true}))
		opened := must(box.SetNetwork(ctx, lazycloud.Network{}))
		check(box.SetTTL(ctx, 10*time.Minute))
		listed := slices.ContainsFunc(all(lazycloud.Sandboxes(ctx, "conformance")),
			func(info lazycloud.SandboxInfo) bool { return info.Id.String() == box.ID })
		return map[string]any{
			"blocked": []bool{blocked.BlockNetwork, opened.BlockNetwork, must(box.Network(ctx)).BlockNetwork},
			"listed":  listed,
			"counted": must(lazycloud.GetSandboxStats(ctx, "conformance")).Concurrent >= 1,
		}
	},
	"disks": func(ctx context.Context) any {
		names := []string{}
		for _, disk := range all(lazycloud.Disks(ctx)) {
			names = append(names, disk.Name)
		}
		return names
	},
}

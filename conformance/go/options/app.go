// Command options has one workload for every option an app can set. Nothing
// here ever runs.
package main

import (
	"context"
	"net/http"
	"time"
	"uuid"

	"github.com/AmbientWare/lazycloud-go"
)

var app = lazycloud.NewApp("conformance_options")

func main() { lazycloud.Main(nil, app) }

func nothing(context.Context, lazycloud.None) (lazycloud.None, error) {
	return lazycloud.None{}, nil
}

func startHook(context.Context, lazycloud.StartupContext) error { return nil }

func hook(context.Context, lazycloud.AttemptContext) error { return nil }

var one = []lazycloud.AttemptHook{hook}

var (
	_ = app.Function("plain", nothing, lazycloud.FunctionOptions{})

	_ = app.Function("resourced", nothing, lazycloud.FunctionOptions{
		Resources: lazycloud.Resources{
			CPU: 0.5, CPULimit: 2, Memory: "512Mi", MemoryLimit: "1Gi", Disk: "20Gi",
			GPU: []lazycloud.GPUType{lazycloud.T4, lazycloud.AnyGPU}, GPUCount: 2,
		},
		Placement: lazycloud.Placement{Preemptible: new(false), Region: "us-east", AvailabilityZone: "us-east-1a"},
		Environment: lazycloud.Environment{
			Env: map[string]string{"MODE": "test"}, Secrets: []string{"TOKEN", "TOKEN"}, Metadata: map[string]any{"team": "platform", "tier": 1},
		},
	})

	_ = app.Function("queued", nothing, lazycloud.FunctionOptions{
		Timeout: 90 * time.Second, Concurrency: 4, InProcess: true, KeepWarm: new(time.Duration(0)), MaxPendingTasks: 50,
		Autoscaler: &lazycloud.Autoscaler{MinContainers: 1, MaxContainers: new(5), TasksPerContainer: 2},
		Retries:    new(4), RetryPolicy: &lazycloud.RetryPolicy{
			MaxAttempts: 2, Delay: 1500 * time.Millisecond, Backoff: lazycloud.BackoffExponential, MaxDelay: 30 * time.Second,
			RetryOn: []lazycloud.RetryKind{lazycloud.RetryTimeout},
		},
		CallbackURL: " https://example.com/done ", Authorized: new(false),
	})

	_ = app.Function("scheduled", func(_ context.Context, in struct {
		Day string `json:"day" default:"today"`
	}) (string, error) {
		return in.Day, nil
	}, lazycloud.FunctionOptions{Cron: "every 5m", Retries: new(2), RetryDelay: 3 * time.Second})

	_ = app.Function("daily", nothing, lazycloud.FunctionOptions{Cron: "@daily", Retries: new(0), Timeout: time.Minute})

	_ = app.Function("hooked", nothing, lazycloud.FunctionOptions{
		OnStart: []lazycloud.StartHook{startHook, startHook}, OnStop: []lazycloud.StopHook{startHook},
		Hooks: lazycloud.Hooks{
			OnRunning: one, OnSuccess: one, OnError: one, OnRetry: one, OnFailure: one, OnFinish: []lazycloud.AttemptHook{hook, hook},
		},
	})

	_ = app.Function("pinned", nothing, lazycloud.FunctionOptions{Placement: lazycloud.Placement{Machine: "lab"}})

	_ = app.Function("armed", nothing, lazycloud.FunctionOptions{
		Environment: lazycloud.Environment{Image: &lazycloud.Image{Architecture: lazycloud.ARM64}},
		RetryPolicy: &lazycloud.RetryPolicy{MaxAttempts: 3, Delay: time.Minute}, RetryDelay: time.Second,
		Autoscaler: &lazycloud.Autoscaler{MinContainers: 1, MaxContainers: new(3)},
	})

	_ = app.Function("dockered", nothing, lazycloud.FunctionOptions{
		Environment: lazycloud.Environment{Docker: true, Image: &lazycloud.Image{Docker: true}},
	})

	_ = app.Function("stored", nothing, lazycloud.FunctionOptions{Environment: lazycloud.Environment{Volumes: []lazycloud.VolumeMount{
		lazycloud.Volume{Name: "shared"},
		lazycloud.Volume{Name: "models", MountPath: "/models", ReadOnly: true},
		lazycloud.CloudBucket{
			Name: "assets", MountPath: "/assets", ReadOnly: true, AccessKey: "ASSETS_KEY", SecretKey: "ASSETS_SECRET",
			Endpoint: "https://objects.example.com", Region: "us-east-1", ForcePathStyle: true, Bucket: "company-assets", Prefix: "public",
		},
		lazycloud.CloudBucket{Name: "logs", MountPath: "/logs", AccessKey: "KEY", SecretKey: "SECRET"},
	}}})
)

var (
	database = lazycloud.Postgres{Name: "main", Size: "medium", Disk: "50Gi", HighAvailability: true, Public: true}
	cache    = lazycloud.Valkey{Name: "cache", Cache: true}

	_ = app.Function("connected", nothing, lazycloud.FunctionOptions{Environment: lazycloud.Environment{
		Databases: []lazycloud.DatabaseUse{
			database, cache, database.Credential("reports", lazycloud.ReadOnly), database.Credential("writer", ""), cache.Credential("reader", lazycloud.ReadOnly),
		},
	}})
)

type Address struct {
	City  string  `json:"city"`
	Zip   *string `json:"zip"`
	Floor float64 `json:"floor" default:"2"`
}

type Person struct {
	Name     string         `json:"name"`
	Age      int            `json:"age"`
	Score    float64        `json:"score"`
	Active   bool           `json:"active"`
	Born     time.Time      `json:"born"`
	Address  Address        `json:"address"`
	Tags     []string       `json:"tags"`
	Limits   map[string]int `json:"limits"`
	Previous []Address      `json:"previous,omitzero"`
}

type Branch struct {
	Name     string   `json:"name"`
	Branches []Branch `json:"branches,omitzero"`
}

var (
	_ = app.Function("typed", func(context.Context, struct {
		Person     Person            `json:"person"`
		Level      string            `json:"level" schema:"enum=low|high"`
		Day        lazycloud.Date    `json:"day"`
		Tree       Branch            `json:"tree"`
		Counts     map[string]int    `json:"counts"`
		Loose      map[string]any    `json:"loose"`
		Ticket     uuid.UUID         `json:"ticket"`
		Count      int               `json:"count" default:"3"`
		Exact      bool              `json:"exact" default:"false"`
		LevelOrLow string            `json:"level_or_low" default:"low" schema:"enum=low|high"`
		Note       *string           `json:"note"`
		Scale      *int              `json:"scale" default:"1"`
		Raw        any               `json:"raw" default:"null"`
		Kinds      *[]string         `json:"kinds" schema:"enum=a|b"`
		Since      lazycloud.Date    `json:"since" default:"2026-12-25"`
		Labels     map[string]string `json:"labels" default:"{\"k\":\"v\"}"`
		Root       Branch            `json:"root" default:"{\"name\":\"root\",\"branches\":[]}"`
	}) ([]Person, error) {
		return nil, nil
	}, lazycloud.FunctionOptions{})

	_ = app.Function("nested", func(context.Context, lazycloud.None) (Branch, error) { return Branch{}, nil }, lazycloud.FunctionOptions{})

	_ = app.Function("media", func(_ context.Context, in struct {
		Photo lazycloud.ImageFile `json:"photo" schema:"allowed_formats=png,max_size=1024x1024"`
		Notes lazycloud.File      `json:"notes"`
	}) (any, error) {
		return in.Photo, nil
	}, lazycloud.FunctionOptions{})
)

var (
	_ = app.Endpoint("quote", func(_ context.Context, in struct {
		Text string `json:"text"`
	}) (map[string]string, error) {
		return map[string]string{"text": in.Text}, nil
	}, lazycloud.EndpointOptions{
		HTTPOptions: lazycloud.HTTPOptions{
			Domain: "Quotes.example.com.", Timeout: 30 * time.Second, Workers: 2, Concurrency: 8, KeepWarm: new(time.Minute), MaxPendingTasks: 20,
			Autoscaler:  &lazycloud.Autoscaler{MaxContainers: new(3), TasksPerContainer: 4},
			CallbackURL: "https://example.com/quoted", Authorized: new(false), Checkpoint: true,
		},
		Route: "quote", Methods: []string{"get", http.MethodPut}, Retries: new(1), RetryDelay: 2 * time.Second,
		OnStart: []lazycloud.StartHook{startHook},
	})

	_ = app.Endpoint("patient", nothing, lazycloud.EndpointOptions{RetryPolicy: &lazycloud.RetryPolicy{Delay: 7 * time.Second}})

	_ = app.Endpoint("simple", func(context.Context, lazycloud.None) (string, error) { return "simple", nil }, lazycloud.EndpointOptions{})

	_ = app.Endpoint("download", func(context.Context, lazycloud.None) (lazycloud.Reply[[]byte], error) {
		return lazycloud.Reply[[]byte]{}, nil
	}, lazycloud.EndpointOptions{})

	_ = app.Realtime("talk", func(_ context.Context, message string) (string, error) { return message, nil }, lazycloud.WebOptions{})

	_ = app.Web("pages", http.NotFoundHandler(), lazycloud.WebOptions{
		HTTPOptions: lazycloud.HTTPOptions{
			Timeout: 45 * time.Second, Workers: 2, Concurrency: 16, KeepWarm: new(30 * time.Second), MaxPendingTasks: 40,
		},
		OnStart: []lazycloud.StartHook{startHook},
	})
)

var (
	_ = app.Pod("bare", lazycloud.PodOptions{})

	_ = app.Pod("server", lazycloud.PodOptions{
		Network: lazycloud.Network{AllowList: []string{"10.0.0.0/8"}},
		Command: []string{"serve", "--port", "8080"}, Ports: map[string]int{"http": 8080, "admin": 9090}, KeepWarm: new(2 * time.Minute),
		Disks: []lazycloud.Disk{{Name: "state", Size: "20Gi", MountPath: "/state"}}, Authorized: new(true),
		Checkpoint: &lazycloud.Checkpoint{
			ReadinessPath: "/ready", ReadinessPort: 9090, ReadinessTimeout: time.Minute, ReadinessInterval: 2 * time.Second,
		},
		HealthCheck: &lazycloud.HealthCheck{Path: "/health", Port: 8080},
	})

	_ = app.Pod("raw", lazycloud.PodOptions{
		Network: lazycloud.Network{BlockNetwork: true}, Ports: map[string]int{"game": 7777}, TCP: true, SSH: true,
		Disks: []lazycloud.Disk{{Name: "root"}},
	})

	_ = app.Pod("restored", lazycloud.PodOptions{
		Ports: map[string]int{"http": 80}, Checkpoint: &lazycloud.Checkpoint{ReadinessPath: "/ready", ReadinessPort: 80},
	})

	_ = app.Sandbox("empty", lazycloud.SandboxOptions{})

	_ = app.Sandbox("workshop", lazycloud.SandboxOptions{
		Environment: lazycloud.Environment{Docker: true}, Network: lazycloud.Network{AllowList: []string{"10.0.0.0/8"}},
		Command: []string{"sh"}, Ports: []int{80, 443}, KeepWarm: new(lazycloud.KeepWarmAlways), Authorized: new(true), SyncLocalDir: true,
	})

	_ = app.Sandbox("sealed", lazycloud.SandboxOptions{Network: lazycloud.Network{BlockNetwork: true}})

	_ = app.Devbox("box", lazycloud.DevboxOptions{
		Resources:   lazycloud.Resources{Memory: "4Gi"},
		Environment: lazycloud.Environment{Image: &lazycloud.Image{Base: "debian:trixie"}},
		RootDisk:    "100Gi", Agents: []lazycloud.Agent{lazycloud.Codex}, Command: []string{"sleep", "infinity"},
		Ports: map[string]int{"web": 3000}, KeepWarm: new(15 * time.Minute),
		Disks: []lazycloud.Disk{{Name: "scratch", MountPath: "/scratch"}},
	})
)

func imagePod(name string, image lazycloud.Image) *lazycloud.Pod {
	return app.Pod(name, lazycloud.PodOptions{Environment: lazycloud.Environment{Image: &image}, Command: []string{"true"}})
}

var (
	_ = imagePod("image_by_id", lazycloud.Image{ID: "img_0123456789abcdef01234567"})
	_ = imagePod("image_from_registry", lazycloud.Image{
		Base:         "registry.example.com/tools:1",
		Credentials:  map[string]string{"REGISTRY_USERNAME": "robot", "REGISTRY_PASSWORD": "sesame"},
		Architecture: lazycloud.ARM64, Commands: []string{"install one", "install two"}, Env: map[string]string{"FLAGS": "-mode=fast -x", "LANG": "C.UTF-8"},
		Secrets: []string{"BUILD_TOKEN"}, GPU: lazycloud.T4,
	})
	_ = imagePod("image_with_python", lazycloud.Image{
		Base: "registry.example.com/python:3", Credentials: map[string]string{"REGISTRY_USERNAME": "", "REGISTRY_PASSWORD": ""},
		PythonVersion: "3.13", PythonPackages: []string{"httpx", "httpx"},
	})
	_ = imagePod("image_from_dockerfile", lazycloud.Image{Dockerfile: "files/Dockerfile"})
	_ = imagePod("image_with_files", lazycloud.Image{Base: "debian:trixie", Include: []string{"./files/*"}})
)

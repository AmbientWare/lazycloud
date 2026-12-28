package main

import (
	"context"
	"os"
	"time"

	"github.com/AmbientWare/lazycloud-go"
)

var app = lazycloud.NewApp("conformance_refused")

type dated struct {
	Day string `json:"day"`
}

func nothing(context.Context, lazycloud.None) (lazycloud.None, error) { return lazycloud.None{}, nil }

func function(options lazycloud.FunctionOptions) func() {
	return func() { app.Function("nothing", nothing, options) }
}

func devbox(options lazycloud.DevboxOptions) func() {
	return func() { app.Devbox("box", options) }
}

var definitions = map[string]func(){
	"twice":    func() { function(lazycloud.FunctionOptions{})(); function(lazycloud.FunctionOptions{})() },
	"name":     func() { app.Function("two words", nothing, lazycloud.FunctionOptions{}) },
	"app_name": func() { app = lazycloud.NewApp("Two Words"); function(lazycloud.FunctionOptions{})() },
	"cron_input": func() {
		app.Function("dated", func(context.Context, dated) (lazycloud.None, error) { return lazycloud.None{}, nil }, lazycloud.FunctionOptions{Cron: "@daily"})
	},
	"cron":             function(lazycloud.FunctionOptions{Cron: "soon"}),
	"endpoint_timeout": func() { app.Endpoint("nothing", nothing, lazycloud.EndpointOptions{Timeout: 24 * time.Hour}) },
	"keep_warm":        function(lazycloud.FunctionOptions{KeepWarm: new(lazycloud.KeepWarmAlways)}),
	"cpu":              function(lazycloud.FunctionOptions{CPU: -1}),
	"concurrency":      function(lazycloud.FunctionOptions{Concurrency: -1}),
	"secret_name":      function(lazycloud.FunctionOptions{Secrets: []string{"two words"}}),
	"pod_port":         func() { app.Pod("server", lazycloud.PodOptions{Ports: map[string]int{"web": 99999}}) },
	"python_version":   function(lazycloud.FunctionOptions{Image: &lazycloud.Image{PythonVersion: "3.10"}}),
	"file_answer": func() {
		app.Endpoint("filed", func(context.Context, lazycloud.None) (lazycloud.File, error) { return lazycloud.File{}, nil }, lazycloud.EndpointOptions{})
	},
	"methods":        func() { app.Endpoint("nothing", nothing, lazycloud.EndpointOptions{Methods: []string{"FETCH"}}) },
	"autoscaler":     function(lazycloud.FunctionOptions{Autoscaler: &lazycloud.Autoscaler{MinContainers: 3, MaxContainers: new(2)}}),
	"memory":         function(lazycloud.FunctionOptions{Memory: "lots"}),
	"any_gpu":        function(lazycloud.FunctionOptions{GPU: []lazycloud.GPUType{lazycloud.AnyGPU, lazycloud.T4}}),
	"machine_region": function(lazycloud.FunctionOptions{Machine: "lab", Region: "us-east"}),
	"callback":       function(lazycloud.FunctionOptions{CallbackURL: "ftp://example.com"}),
	"timeout":        function(lazycloud.FunctionOptions{Timeout: -time.Second}),
	"retries":        function(lazycloud.FunctionOptions{Retries: new(-1)}),
	"database_name":  function(lazycloud.FunctionOptions{Databases: []lazycloud.DatabaseUse{lazycloud.Postgres{Name: "main-ro"}}}),
	"cache_disk":     function(lazycloud.FunctionOptions{Databases: []lazycloud.DatabaseUse{lazycloud.Valkey{Name: "v", Cache: true, Disk: "10Gi"}}}),
	"bucket_keys":    function(lazycloud.FunctionOptions{Volumes: []lazycloud.VolumeMount{lazycloud.CloudBucket{Name: "assets", MountPath: "/assets", AccessKey: "KEY"}}}),
	"volume_path":    function(lazycloud.FunctionOptions{Volumes: []lazycloud.VolumeMount{lazycloud.Volume{Name: "assets", MountPath: "assets"}}}),
	"bucket_path": function(lazycloud.FunctionOptions{Volumes: []lazycloud.VolumeMount{
		lazycloud.CloudBucket{Name: "assets", MountPath: "assets", AccessKey: "KEY", SecretKey: "SECRET"},
	}}),
	"root_disk": func() {
		app.Pod("server", lazycloud.PodOptions{Disks: []lazycloud.Disk{{Name: "state", MountPath: "/"}}})
	},
	"gpu_model":     function(lazycloud.FunctionOptions{GPU: []lazycloud.GPUType{"T5"}}),
	"pod_name":      func() { app.Pod("two words", lazycloud.PodOptions{}) },
	"devbox_disk":   devbox(lazycloud.DevboxOptions{Memory: "4Gi", RootDisk: "1Gi"}),
	"devbox_agents": devbox(lazycloud.DevboxOptions{Memory: "4Gi", RootDisk: "20Gi", Image: &lazycloud.Image{ID: "img_0123456789abcdef01234567"}}),
}

func main() {
	definitions[os.Getenv("CONFORMANCE_REFUSED")]()
	lazycloud.Main(nil, app)
}

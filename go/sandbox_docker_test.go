package lazycloud

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// dockerSandbox is a sandbox whose docker daemon is up when asked a second
// time, and what was started in it.
func dockerSandbox(t *testing.T, routes map[string]route) (*SandboxInstance, func() []api.ProcessRequest) {
	t.Helper()
	routes["POST /containers/{id}/processes"] = process(true, "")
	routes["GET /containers/{id}/processes/{pid}"] = inTurn(process(false, ""), replyJSON(map[string]any{"pid": 12, "running": false, "exit_code": 0}))
	sandbox, platform := runningSandbox(t, routes)
	return sandbox, func() []api.ProcessRequest {
		var started []api.ProcessRequest
		for _, call := range platform.calls("POST /containers/" + taskNumber(1).String() + "/processes") {
			started = append(started, read[api.ProcessRequest](t, call.body))
		}
		return started
	}
}

func TestSandboxOperationsRunTheCommandTheyName(t *testing.T) {
	sandbox, started := dockerSandbox(t, map[string]route{})
	docker := sandbox.Docker
	stack, elsewhere := docker.Compose("", ""), docker.Compose("dev.yml", "/srv")
	type operation = func(ctx context.Context) (ProcessInfo, error)
	asked := []string{"docker", "info"}
	if _, err := docker.Images(t.Context()); err != nil {
		t.Fatal(err)
	}
	if first := started(); len(first) != 3 || !slices.Equal(first[0].Args, asked) || !slices.Equal(first[1].Args, asked) || !slices.Equal(first[2].Args, []string{"docker", "images"}) {
		t.Fatalf("a daemon that was up when asked twice got %+v", first)
	}
	for _, test := range []struct {
		run  operation
		want []string
		dir  string
		env  map[string]string
	}{
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return docker.Run(ctx, DockerRun{
				Image: "nginx", Command: []string{"serve", "a b"}, Name: "web", Detach: true, Remove: true, Dir: "/srv",
				Ports: map[string]string{"8080": "80", "127.0.0.1:53": "53/udp"}, Env: map[string]string{"B": "2", "A": "x=1"}, Volumes: map[string]string{"/data": "/d:ro"},
			})
		}, want: []string{
			"docker", "run", "--detach", "--rm", "--name", "web", "--publish", "127.0.0.1:53:53/udp", "--publish", "8080:80",
			"--env", "A=x=1", "--env", "B=2", "--volume", "/data:/d:ro", "nginx", "serve", "a b",
		}, dir: "/srv"},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return docker.Run(ctx, DockerRun{Image: "nginx"})
		}, want: []string{"docker", "run", "nginx"}},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return docker.Build(ctx, DockerBuild{Tag: "app", Context: "web", Dockerfile: "web/Dockerfile", Args: map[string]string{"V": "1"}})
		}, want: []string{"docker", "build", "-t", "app", "-f", "web/Dockerfile", "--build-arg", "V=1", "web"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Build(ctx, DockerBuild{Tag: "app"}) }, want: []string{"docker", "build", "-t", "app", "."}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Pull(ctx, "nginx") }, want: []string{"docker", "pull", "nginx"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Push(ctx, "nginx") }, want: []string{"docker", "push", "nginx"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Tag(ctx, "a", "b") }, want: []string{"docker", "tag", "a", "b"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Ps(ctx, false) }, want: []string{"docker", "ps"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Ps(ctx, true) }, want: []string{"docker", "ps", "--all"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Logs(ctx, "web") }, want: []string{"docker", "logs", "web"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Exec(ctx, "web", "ls", "-l") }, want: []string{"docker", "exec", "web", "ls", "-l"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Stop(ctx, "a", "b") }, want: []string{"docker", "stop", "a", "b"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Rm(ctx, true, "a", "b") }, want: []string{"docker", "rm", "--force", "a", "b"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.Rmi(ctx, false, "a") }, want: []string{"docker", "rmi", "a"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.VolumeCreate(ctx, "v") }, want: []string{"docker", "volume", "create", "v"}},
		{run: docker.VolumeLs, want: []string{"docker", "volume", "ls"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return docker.VolumeRm(ctx, "v", "w") }, want: []string{"docker", "volume", "rm", "v", "w"}},
		{run: func(ctx context.Context) (ProcessInfo, error) { return stack.Up(ctx, ComposeUp{}) }, want: []string{"docker", "compose", "-f", "docker-compose.yml", "up", "--detach"}},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return elsewhere.Up(ctx, ComposeUp{Attach: true, Build: true})
		}, want: []string{"docker", "compose", "-f", "dev.yml", "up", "--build"}, dir: "/srv"},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return stack.Down(ctx, ComposeDown{Volumes: true, RemoveOrphans: true})
		}, want: []string{"docker", "compose", "-f", "docker-compose.yml", "down", "--volumes", "--remove-orphans"}},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return stack.Logs(ctx, ComposeLogs{Service: "web", Tail: new(0)})
		}, want: []string{"docker", "compose", "-f", "docker-compose.yml", "logs", "--tail", "0", "web"}},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			following, err := elsewhere.FollowLogs(ctx, ComposeLogs{})
			if err != nil {
				return ProcessInfo{}, err
			}
			return following.Info(ctx)
		}, want: []string{"docker", "compose", "-f", "dev.yml", "logs", "--follow"}, dir: "/srv"},
		{run: stack.Ps, want: []string{"docker", "compose", "-f", "docker-compose.yml", "ps"}},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return stack.Build(ctx, ComposeBuild{NoCache: true, Pull: true})
		}, want: []string{"docker", "compose", "-f", "docker-compose.yml", "build", "--no-cache", "--pull"}},
		{run: func(ctx context.Context) (ProcessInfo, error) {
			return sandbox.RunCode(ctx, SandboxCode{Code: "print(1)", Dir: "/srv", Env: map[string]string{"A": "1"}})
		}, want: []string{"python3", "-c", "print(1)"}, dir: "/srv", env: map[string]string{"A": "1"}},
	} {
		before := len(started())
		_, err := test.run(t.Context())
		ran := started()[before:]
		if err != nil || len(ran) != 1 || !slices.Equal(ran[0].Args, test.want) {
			t.Errorf("want %q, got %+v, %v", test.want, ran, err)
			continue
		}
		dir := test.dir
		if dir == "" {
			dir = "/workspace"
		}
		if *ran[0].Cwd != dir || len(test.env) > 0 && (*ran[0].Env)["A"] != test.env["A"] {
			t.Errorf("%q ran in %s with %v", test.want, *ran[0].Cwd, ran[0].Env)
		}
	}
}

func TestARegistryPasswordIsNoArgument(t *testing.T) {
	sandbox, started := dockerSandbox(t, map[string]route{})
	if _, err := sandbox.Docker.Login(t.Context(), DockerLogin{Username: "me", Password: "hidden", PasswordEnv: "TOKEN"}); err != nil {
		t.Fatal(err)
	}
	login := started()[2]
	if slices.ContainsFunc(login.Args, func(argument string) bool { return argument == "hidden" }) || (*login.Env)["TOKEN"] != "hidden" {
		t.Fatalf("signed in with %q and %v", login.Args, login.Env)
	}
}

func TestAStackNamesTheServicesOfItsFile(t *testing.T) {
	var asked []string
	sandbox, _ := dockerSandbox(t, map[string]route{"GET /containers/{id}/files/content": func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("path"))
		_, _ = w.Write([]byte("services:\n  web: {image: nginx}\n  db: {image: postgres}\nvolumes: {data: {}}\n"))
	}})
	for _, stack := range []ComposeStack{sandbox.Docker.Compose("", "/srv"), sandbox.Docker.Compose("/etc/dev.yml", "")} {
		if services, err := stack.Services(t.Context()); err != nil || !slices.Equal(services, []string{"db", "web"}) {
			t.Errorf("got %q, %v", services, err)
		}
	}
	if !slices.Equal(asked, []string{"/srv/docker-compose.yml", "/etc/dev.yml"}) {
		t.Errorf("read %q", asked)
	}
}

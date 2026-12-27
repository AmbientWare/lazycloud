package lazycloud

import (
	"slices"
	"testing"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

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

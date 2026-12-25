package conformance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// UseRepositoryPrograms makes the CLI and Python of the repository at root the
// ones this process starts.
func UseRepositoryPrograms(root string) error {
	programs, err := filepath.Abs(filepath.Join(root, ".venv", "bin"))
	if err == nil {
		_, err = os.Stat(filepath.Join(programs, "lazycloud"))
	}
	if err == nil {
		err = os.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if err != nil {
		return fmt.Errorf("the conformance suite needs the repository's virtual environment (uv sync --group dev): %w", err)
	}
	return nil
}

// Client is a laptop signed in to the workspace "ws" of a platform.
type Client struct {
	Endpoint string
	Token    string
	// Home is where the CLI keeps its state.
	Home string
	// Env is added to the environment of what Command starts.
	Env []string
}

// Command is a program to run in directory as the client.
func (c Client) Command(t *testing.T, directory, program string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), program, args...) //nolint:gosec // The registered languages name the program.
	cmd.Dir = directory
	cmd.Env = append(append(os.Environ(), "LAZYCLOUD_HOME="+c.Home, "LAZYCLOUD_ENDPOINT="+c.Endpoint, "LAZYCLOUD_TOKEN="+c.Token,
		"LAZYCLOUD_WORKSPACE=ws", "PYTHONDONTWRITEBYTECODE=1"), c.Env...)
	return cmd
}

// Run runs a program to its end and returns its stdout.
func (c Client) Run(t *testing.T, directory, program string, args ...string) []byte {
	t.Helper()
	cmd := c.Command(t, directory, program, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %v: %v\n%s%s", program, args, err, &stdout, &stderr)
	}
	return stdout.Bytes()
}

// Header signs a request in.
func (c Client) Header() http.Header {
	return http.Header{"Authorization": {"Bearer " + c.Token}}
}

// Get reads a path of the workspace's API into a value and reports whether it
// was there.
func (c Client) Get(t *testing.T, path string, into any) bool {
	t.Helper()
	status, body, _ := testkit.Get(t, c.Endpoint+"/v1/workspaces/ws/"+path, c.Header())
	if status == http.StatusNotFound {
		return false
	}
	if status != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, status, body)
	}
	if err := json.Unmarshal(body, into); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return true
}

// Workload is what the platform keeps of a deployed one.
type Workload struct {
	URL  string
	Spec json.RawMessage
}

// Workloads are an app's by name.
func (c Client) Workloads(t *testing.T, app string) map[string]Workload {
	t.Helper()
	var page apitypes.WorkloadPage
	c.Get(t, "workloads?limit=1000&app="+app, &page)
	workloads := map[string]Workload{}
	for _, listed := range page.Workloads {
		var detail struct {
			Release struct {
				Spec json.RawMessage `json:"spec"`
			} `json:"release"`
			HTTP *apitypes.HttpUrls `json:"http"`
		}
		c.Get(t, "apps/"+app+"/workloads/"+string(listed.Kind)+"/"+listed.Name, &detail)
		workload := Workload{Spec: detail.Release.Spec}
		if detail.HTTP != nil {
			workload.URL = detail.HTTP.Url
		}
		workloads[listed.Name] = workload
	}
	return workloads
}

// Contract is the client contract the platform keeps for a function.
func (w Workload) Contract(t *testing.T) json.RawMessage {
	t.Helper()
	var spec struct {
		Contract json.RawMessage `json:"client_contract"`
	}
	if err := json.Unmarshal(w.Spec, &spec); err != nil {
		t.Fatal(err)
	}
	return spec.Contract
}

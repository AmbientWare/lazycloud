package conformance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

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

const interruptGrace = 30 * time.Second

type Client struct {
	Endpoint string
	Token    string
	Home     string
	Env      []string
}

func (c Client) Command(ctx context.Context, directory, program string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, program, args...) //nolint:gosec // The registered languages name the program.
	cmd.Dir = directory
	cmd.Env = append(append(os.Environ(), "LAZYCLOUD_HOME="+c.Home, "LAZYCLOUD_ENDPOINT="+c.Endpoint, "LAZYCLOUD_TOKEN="+c.Token,
		"LAZYCLOUD_WORKSPACE=ws", "PYTHONDONTWRITEBYTECODE=1"), c.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = interruptGrace
	return cmd
}

func (c Client) Run(ctx context.Context, directory string, command ...string) Ran {
	cmd := c.Command(ctx, directory, command[0], command[1:]...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err != nil {
		err = fmt.Errorf("%s: %w", strings.Join(command, " "), err)
	}
	return Ran{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(), Err: err}
}

func (c Client) Deploy(t *testing.T, directory string) {
	t.Helper()
	if ran := c.Run(t.Context(), directory, "lazycloud", "deploy"); ran.Err != nil {
		t.Fatalf("%v:\n%s%s", ran.Err, ran.Stdout, ran.Stderr)
	}
}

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

const recordPreview = `
import sys
from lazycloud.abstractions.serve import write_serve_preview
name, app, endpoint, preview, url = sys.argv[1:]
write_serve_preview(
    kind="function", name=name, app=app, workspace="ws", endpoint=endpoint, preview_id=preview, container_id="", url=url
)`

func (c Client) preview(t *testing.T, function string) string {
	t.Helper()
	var spec apitypes.WorkloadSpec
	if err := json.Unmarshal(c.Workloads(t, AppName)[function].Spec, &spec); err != nil {
		t.Fatal(err)
	}
	spec.Image.Reference = nil // The platform's to say.
	body, err := json.Marshal(apitypes.PreviewRequest{Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	var preview apitypes.Preview
	c.send(t.Context(), t, http.MethodPost, "apps/"+AppName+"/previews", body, &preview)
	t.Cleanup(func() {
		c.send(context.WithoutCancel(t.Context()), t, http.MethodDelete, "previews/"+preview.Id.String(), nil, &preview)
	})
	recorded := c.Run(t.Context(), ".", "python3", "-c", recordPreview, function, AppName, c.Endpoint, preview.Id.String(), preview.Url)
	if recorded.Err != nil {
		t.Fatalf("%v:\n%s", recorded.Err, recorded.Stderr)
	}
	return preview.Id.String()
}

func (c Client) send(ctx context.Context, t *testing.T, method, path string, body []byte, into any) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, c.Endpoint+"/v1/workspaces/ws/"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = c.Header()
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode >= http.StatusMultipleChoices {
		t.Fatalf("%s %s: %s %s %v", method, path, resp.Status, answer, err)
	}
	if err := json.Unmarshal(answer, into); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
}

type Workload struct {
	URL  string
	Spec json.RawMessage
}

func (c Client) Workloads(t *testing.T, app string) map[string]Workload {
	t.Helper()
	var page apitypes.WorkloadPage
	c.Get(t, "workloads?limit=1000&app="+app, &page)
	workloads := map[string]Workload{}
	for _, listed := range page.Workloads {
		var detail struct {
			Release struct {
				Spec json.RawMessage `json:"spec"`
				URL  string          `json:"url"`
			} `json:"release"`
		}
		c.Get(t, "apps/"+app+"/workloads/"+string(listed.Kind)+"/"+listed.Name, &detail)
		workloads[listed.Name] = Workload{Spec: detail.Release.Spec, URL: detail.Release.URL}
	}
	return workloads
}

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

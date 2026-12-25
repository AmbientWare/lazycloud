//go:build hostruntime

package acceptance

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/conformance"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const conformanceDir = "../conformance"

// Every case of the conformance suite holds for each language's app, deployed
// by the CLI.
func TestEveryLanguageGivesTheSameResultsOnThePlatform(t *testing.T) {
	t.Parallel()
	languages, err := conformance.Languages(conformanceDir)
	if err != nil {
		t.Fatal(err)
	}
	cases, err := conformance.Cases(conformanceDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, language := range languages {
		t.Run(language.Name, func(t *testing.T) {
			t.Parallel()
			p := startServer(t, serverOptions{storeInReach: true})
			p.runAgent()
			p.awaitHost()
			client := p.conformanceClient()
			client.Run(t, filepath.Join(conformanceDir, language.Name), "lazycloud", "deploy", language.App)
			client.Run(t, filepath.Join(conformanceDir, "reference"), "lazycloud", "deploy", "app")
			// The cases run at once, past what an account without a card may.
			dbtest.Exec(t, p.pool, "update billing_accounts set terms_version = 'business-v2', payment_method_attached_at = now()")
			deployed := deployedApp{platform: p, client: client, language: language, workloads: client.Workloads(t, conformance.AppName)}
			conformance.Check(t, deployed, cases)
			t.Run("a cron function runs with its defaults when it is due", deployed.cronRuns)
			t.Run("a served preview runs the edited handler until it is stopped", deployed.previewFollowsEdits)
		})
	}
}

// conformanceClient signs a laptop in, with the secrets and the bucket the
// apps name.
func (p *platform) conformanceClient() conformance.Client {
	p.t.Helper()
	for name, value := range map[string]string{
		"CONFORMANCE_SECRET": "conformance-" + uuid.NewString(), "BUCKET_KEY": objectStore.AccessKeyID, "BUCKET_SECRET": objectStore.SecretAccessKey,
	} {
		if _, err := p.secrets.Create(p.t.Context(), p.workspace.ID, name, value); err != nil {
			p.t.Fatal(err)
		}
	}
	return conformance.Client{Endpoint: p.api, Token: p.token, Home: p.t.TempDir(), Env: []string{
		"CONFORMANCE_BUCKET=" + objectStore.Bucket, "CONFORMANCE_BUCKET_ENDPOINT=" + tlsStore.Endpoint,
		"CONFORMANCE_BUCKET_REGION=" + objectStore.Region,
	}}
}

// deployedApp is a conformance.Platform: one language's app on a platform of
// its own.
type deployedApp struct {
	platform  *platform
	client    conformance.Client
	language  conformance.Language
	workloads map[string]conformance.Workload
}

func (d deployedApp) Call(t *testing.T, call conformance.Call) conformance.Outcome {
	t.Helper()
	app := conformance.AppName
	if call.Reference {
		app = conformance.ReferenceApp
	}
	var submitted apitypes.SubmitTasksResponse
	request := apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{{Value: call.Input}}}
	path := "/v1/workspaces/ws/apps/" + app + "/workloads/function/" + call.Workload + "/tasks"
	if status := d.platform.in(t).apiCall(http.MethodPost, path, request, &submitted); status != http.StatusCreated {
		t.Fatalf("submit: %d", status)
	}
	return d.outcome(t, submitted.Tasks[0].Id.String())
}

func (d deployedApp) outcome(t *testing.T, id string) conformance.Outcome {
	t.Helper()
	outcome := conformance.Outcome{Failure: d.platform.in(t).finished(id).Failure}
	if outcome.Failure == nil {
		var result apitypes.Payload
		d.client.Get(t, "tasks/"+id+"/result", &result)
		outcome.Result = result.Value
	}
	status, body, _ := testkit.Get(t, d.client.Endpoint+"/v1/workspaces/ws/tasks/"+id+"/logs", d.client.Header())
	if status != http.StatusOK {
		t.Fatalf("the task's log: %d %s", status, body)
	}
	lines := bufio.NewScanner(bytes.NewReader(body))
	for lines.Scan() {
		var entry apitypes.LogEntry
		if err := json.Unmarshal(lines.Bytes(), &entry); err != nil {
			t.Fatal(err)
		}
		switch entry.Stream {
		case apitypes.LogEntryStreamStdout:
			outcome.Output.Stdout = append(outcome.Output.Stdout, entry.Data)
		case apitypes.LogEntryStreamStderr:
			outcome.Output.Stderr = append(outcome.Output.Stderr, entry.Data)
		case apitypes.LogEntryStreamSystem:
		}
	}
	return outcome
}

func (d deployedApp) Contract(t *testing.T, workload string) json.RawMessage {
	t.Helper()
	return d.workloads[workload].Contract(t)
}

func (d deployedApp) URL(t *testing.T, workload string) string {
	t.Helper()
	return d.workloads[workload].URL
}

func (d deployedApp) Client() *http.Client { return d.platform.client }

func (d deployedApp) Header() http.Header { return d.client.Header() }

func (d deployedApp) RequestOutput(t *testing.T, _, request string) conformance.Output {
	t.Helper()
	var logged apitypes.ContainerLogList
	var output conformance.Output
	d.client.Get(t, "requests/"+request+"/logs", &logged)
	for _, entry := range logged.Data {
		switch entry.Stream {
		case apitypes.ContainerLogEntryStreamStdout:
			output.Stdout = append(output.Stdout, entry.Data)
		case apitypes.ContainerLogEntryStreamStderr:
			output.Stderr = append(output.Stderr, entry.Data)
		case apitypes.ContainerLogEntryStreamSystem:
		}
	}
	return output
}

func (d deployedApp) Laptop(t *testing.T, part string) []byte {
	t.Helper()
	command := append(append([]string{}, d.language.Laptop...), part)
	return d.client.Run(t, filepath.Join(conformanceDir, d.language.Name), command[0], command[1:]...)
}

func (d deployedApp) cronRuns(t *testing.T) {
	t.Parallel()
	p := d.platform.in(t)
	if _, err := p.pool.Exec(t.Context(), "update schedules set next_fire_at = now()"); err != nil {
		t.Fatal(err)
	}
	if err := p.schedules.Fire(t.Context(), p.logger); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := p.pool.QueryRow(t.Context(), "select id::text from tasks where scheduled_for is not null").Scan(&id); err != nil {
		t.Fatal(err)
	}
	if ended := d.outcome(t, id); string(ended.Result) != `"clock ticked"` {
		t.Fatalf("the scheduled run ended %s %+v", ended.Result, ended.Failure)
	}
}

func (d deployedApp) previewFollowsEdits(t *testing.T) {
	t.Parallel()
	p := d.platform.in(t)
	program := d.copyProgram(t)
	// A laptop of its own: the other cases' requests must not find the preview.
	client := d.client
	client.Home = t.TempDir()
	serve := client.Command(t, program, "lazycloud", "serve", d.language.App+":greet")
	var printed bytes.Buffer
	serve.Stdout, serve.Stderr = &printed, &printed
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- serve.Wait() }()
	answers := func(name, want string) func() bool {
		return func() bool {
			select {
			case err := <-ended:
				t.Fatalf("lazycloud serve ended (%v):\n%s", err, &printed)
			default:
			}
			var preview apitypes.Preview
			var id string
			if p.pool.QueryRow(t.Context(), "select release_id::text from previews").Scan(&id) != nil || !d.client.Get(t, "previews/"+id, &preview) ||
				preview.State != apitypes.PreviewStateReady {
				return false
			}
			status, _, body := p.call(http.MethodPost, preview.Url, `{"name": "`+name+`"}`)
			return status == http.StatusOK && body == want
		}
	}
	testkit.Eventually(t, "the preview to answer", answers("ada", "hello ada"))
	replaceGreeting(t, program)
	testkit.Eventually(t, "the edited handler to answer", answers("bob", "howdy bob"))
	if err := serve.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Errorf("lazycloud serve did not stop cleanly (%v):\n%s", err, &printed)
	}
	if !strings.Contains(printed.String(), "greeting bob") {
		t.Errorf("lazycloud serve did not print the handler's output:\n%s", &printed)
	}
	testkit.Eventually(t, "the preview's container to stop", func() bool {
		var live int
		if err := p.pool.QueryRow(t.Context(), "select count(*) from containers join previews using (release_id) where state <> 'stopped'").Scan(&live); err != nil {
			t.Fatal(err)
		}
		return live == 0
	})
}

// copyProgram copies the language's app to edit it. A program that names a
// directory of the repository by a relative path finds it beside the copy.
func (d deployedApp) copyProgram(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	program := filepath.Join(root, "conformance", d.language.Name)
	if err := os.CopyFS(program, os.DirFS(filepath.Join(conformanceDir, d.language.Name))); err != nil {
		t.Fatal(err)
	}
	sdk, err := filepath.Abs("../go")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sdk, filepath.Join(root, "go")); err != nil {
		t.Fatal(err)
	}
	return program
}

func replaceGreeting(t *testing.T, program string) {
	t.Helper()
	err := filepath.WalkDir(program, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(source, []byte(`"hello"`)) {
			return err
		}
		return os.WriteFile(path, bytes.ReplaceAll(source, []byte(`"hello"`), []byte(`"howdy"`)), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

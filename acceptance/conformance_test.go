//go:build hostruntime

package acceptance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/conformance"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const conformanceDir = "../conformance"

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
			operations, err := conformance.NewOperations()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if missing := operations.Missing(language.Name); len(missing) > 0 && everyCaseRan() {
					t.Errorf("the %s SDK never called %s", language.Name, strings.Join(missing, ", "))
				}
			})
			p := startServer(t, serverOptions{storeInReach: true, databases: true, observe: operations.Observe})
			p.runAgent()
			p.awaitHost()
			client := p.conformanceClient()
			client.Deploy(t, filepath.Join(conformanceDir, language.Name))
			client.Deploy(t, filepath.Join(conformanceDir, "reference"))
			deployed := deployedApp{platform: p, client: client, language: language, workloads: client.Workloads(t, conformance.AppName)}
			conformance.Check(t, deployed, language, cases)
			t.Run("a cron function runs with its defaults when it is due", deployed.cronRuns)
			t.Run("a served preview follows every save, those that do not load too, until it is stopped", deployed.previewFollowsEdits)
		})
	}
}

// everyCaseRan is false when -run chose among a language's cases.
func everyCaseRan() bool {
	return strings.Count(flag.Lookup("test.run").Value.String(), "/") < 2
}

func (p *platform) conformanceClient() conformance.Client {
	p.t.Helper()
	var developer uuid.UUID
	if err := p.pool.QueryRow(p.t.Context(), "select id from users").Scan(&developer); err != nil {
		p.t.Fatal(err)
	}
	dbtest.Waive(p.t, p.pool, developer)
	dbtest.Exec(p.t, p.pool, "insert into disks (workspace_id, name, size_bytes) values ($1, 'laptop-disk', 1 << 30)", uuid.UUID(p.workspace.ID))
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

type deployedApp struct {
	platform  *platform
	client    conformance.Client
	language  conformance.Language
	workloads map[string]conformance.Workload
}

//nolint:contextcheck // The platform's helpers bound their waits themselves.
func (d deployedApp) Call(_ context.Context, t *testing.T, call conformance.Call) conformance.Outcome {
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

func (d deployedApp) Caller(t *testing.T) string {
	t.Helper()
	host, _, err := net.SplitHostPort(d.platform.edgeAddr)
	if err != nil {
		t.Fatal(err)
	}
	return host
}

func (d deployedApp) API() conformance.Client { return d.client }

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
	program := d.language.Copy(t)
	client := d.client
	client.Home = t.TempDir()
	const greetPreviews = "previews p join releases r on r.id = p.release_id join workloads w on w.id = r.workload_id and w.name = 'greet'"
	serve := client.Command(t.Context(), program, "lazycloud", "serve", "app:greet")
	printed := &printing{}
	serve.Stdout, serve.Stderr = printed, printed
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- serve.Wait() }()
	running := func() {
		select {
		case err := <-ended:
			t.Fatalf("lazycloud serve ended (%v):\n%s", err, printed)
		default:
		}
	}
	answers := func(name, want string) func() bool {
		return func() bool {
			running()
			var preview apitypes.Preview
			var id string
			if p.pool.QueryRow(t.Context(), "select p.release_id::text from "+greetPreviews).Scan(&id) != nil || !d.client.Get(t, "previews/"+id, &preview) ||
				preview.State != apitypes.PreviewStateReady {
				return false
			}
			status, _, body := p.call(http.MethodPost, preview.Url, `{"name": "`+name+`"}`)
			return status == http.StatusOK && body == want
		}
	}
	testkit.Eventually(t, "the preview to answer", answers("ada", "hello ada"))
	files, err := filepath.Glob(filepath.Join(program, "app.*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("%s: the app is one file named app: %v, %v", program, files, err)
	}
	source := files[0]
	good, err := os.ReadFile(source)
	if greetings := bytes.Count(good, []byte("hello")); err != nil || greetings != 1 {
		t.Fatalf("%s: the greeting is in it once, not %d times (%v)", source, greetings, err)
	}
	greet := func(greeting string) {
		save(t, source, bytes.Replace(good, []byte("hello"), []byte(greeting), 1))
	}
	greet("howdy")
	testkit.Eventually(t, "the edited handler to answer", answers("bob", "howdy bob"))
	requested := client.Run(t.Context(), program, append(slices.Clone(d.language.Laptop), "previewed")...)
	if requested.Err != nil || !strings.Contains(string(requested.Stdout), "howdy eve") {
		t.Errorf("a program's request did not reach the preview (%v): %s%s", requested.Err, requested.Stdout, requested.Stderr)
	}
	said := len(printed.String())
	save(t, source, append(slices.Clone(good), "\n(((\n"...))
	testkit.Eventually(t, "lazycloud serve to name the file that is no program", func() bool {
		running()
		return strings.Contains(printed.String()[said:], filepath.Base(source))
	})
	greet("welcome")
	testkit.Eventually(t, "the handler to answer after a save that is no program", answers("dan", "welcome dan"))
	// The program crashes once the file is gone, so the save after it arrives
	// while the crash is on its way. It answers nothing until then.
	runs := func() string {
		var changes string
		if err := p.pool.QueryRow(t.Context(), "select encode(c.changes_sha256, 'hex') from containers c join "+greetPreviews+" on p.release_id = c.release_id where c.changes_sha256 is not null order by c.created_at desc limit 1").Scan(&changes); err != nil {
			t.Fatal(err)
		}
		return changes
	}
	welcomed := runs()
	crash := filepath.Join(program, "crash_on_load")
	save(t, crash, nil)
	testkit.Eventually(t, "the program that crashes in its container to replace the last", func() bool {
		running()
		return runs() != welcomed
	})
	if err := os.Remove(crash); err != nil {
		t.Fatal(err)
	}
	greet("hey")
	testkit.Eventually(t, "the handler to answer after a save that crashes in its container", answers("fay", "hey fay"))
	if err := serve.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; err != nil {
		t.Errorf("lazycloud serve did not stop cleanly (%v):\n%s", err, printed)
	}
	if !strings.Contains(printed.String(), "greeting bob") {
		t.Errorf("lazycloud serve did not print the handler's output:\n%s", printed)
	}
	testkit.Eventually(t, "the preview's container to stop", func() bool {
		var live int
		if err := p.pool.QueryRow(t.Context(), "select count(*) from containers c join "+greetPreviews+" on p.release_id = c.release_id where c.state <> 'stopped'").Scan(&live); err != nil {
			t.Fatal(err)
		}
		return live == 0
	})
}

type printing struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (p *printing) Write(data []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.text.Write(data)
}

func (p *printing) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.text.String()
}

func save(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

//go:build cloudaccount

// Package databasecheck checks managed databases on a running platform
// whose fleet is real EC2: a database reaches ready on its own host and
// another workload of the workspace reaches it by name, a stop is clean,
// data outlives its host, and a backup restores into a new database. It
// drives the public API only, and ends a database's instance through EC2
// as a failed machine would. It creates paid hosts, volumes and snapshots
// and deletes what it made; run it only with the owner's approval.
//
// It needs a platform whose presigned upload URLs this machine reaches, and:
//
//	LAZYCLOUD_TEST_ENDPOINT, LAZYCLOUD_TEST_TOKEN, LAZYCLOUD_TEST_WORKSPACE
//	    the platform's API, a token and a workspace that may have databases
//	LAZYCLOUD_EC2_ACCEPTANCE_FLEET    the platform's LAZYCLOUD_FLEET_NAME
//	LAZYCLOUD_EC2_ACCEPTANCE_REGION   the fleet region its databases run in
//	LAZYCLOUD_EC2_ACCEPTANCE_PROFILE  AWS profile that may describe and
//	    terminate the fleet's instances; unset uses the default credentials
//
// Without the first four the tests skip:
//
//	go test -tags cloudaccount -count=1 -timeout 30m -v ./acceptance/databasecheck
package databasecheck

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

//go:embed client.py
var clientSource string

const hostWait = 20 * time.Minute

const (
	cleanShutdown = "database system is shut down"
	crashRecovery = "automatic recovery in progress"
)

type check struct {
	t                          *testing.T
	endpoint, token, workspace string
	fleet                      string
	ec2                        *ec2.Client
	run                        string
	app                        string
}

func newCheck(t *testing.T) *check {
	t.Helper()
	c := &check{
		t: t, endpoint: strings.TrimRight(os.Getenv("LAZYCLOUD_TEST_ENDPOINT"), "/"), token: os.Getenv("LAZYCLOUD_TEST_TOKEN"),
		workspace: os.Getenv("LAZYCLOUD_TEST_WORKSPACE"), fleet: os.Getenv("LAZYCLOUD_EC2_ACCEPTANCE_FLEET"),
		run: uuid.NewString()[:8],
	}
	region := os.Getenv("LAZYCLOUD_EC2_ACCEPTANCE_REGION")
	if c.endpoint == "" || c.token == "" || c.workspace == "" || c.fleet == "" || region == "" {
		t.Skip("set LAZYCLOUD_TEST_ENDPOINT, LAZYCLOUD_TEST_TOKEN, LAZYCLOUD_TEST_WORKSPACE, LAZYCLOUD_EC2_ACCEPTANCE_FLEET and LAZYCLOUD_EC2_ACCEPTANCE_REGION to a platform with an EC2 fleet")
	}
	options := []func(*config.LoadOptions) error{config.WithRegion(region)}
	if profile := os.Getenv("LAZYCLOUD_EC2_ACCEPTANCE_PROFILE"); profile != "" {
		options = append(options, config.WithSharedConfigProfile(profile))
	}
	cfg, err := config.LoadDefaultConfig(t.Context(), options...)
	if err != nil {
		t.Fatal(err)
	}
	c.ec2 = ec2.NewFromConfig(cfg)
	return c
}

func (c *check) api(method, path string, body, out any) (int, string) {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+"/v1/workspaces/"+c.workspace+path, reader)
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("decode %s %s (%d): %v: %s", method, path, resp.StatusCode, err, data)
		}
	}
	return resp.StatusCode, string(data)
}

func (c *check) must(method, path string, body, out any) {
	c.t.Helper()
	if status, reply := c.api(method, path, body, out); status/100 != 2 {
		c.t.Fatalf("%s %s: %d %s", method, path, status, reply)
	}
}

func (c *check) create(request apitypes.CreateDatabaseRequest) apitypes.Database {
	c.t.Helper()
	request.Name = request.Name + "-" + c.run
	request.Size = "small"
	var db apitypes.Database
	c.must(http.MethodPost, "/databases", request, &db)
	c.t.Cleanup(func() {
		if status, reply := c.api(http.MethodDelete, "/databases/"+db.Id.String()+"?final_backup=false", nil, nil); status/100 != 2 {
			c.t.Errorf("delete database %s: %d %s", db.Name, status, reply)
		}
	})
	return c.ready(db.Id)
}

func (c *check) ready(id uuid.UUID) apitypes.Database {
	c.t.Helper()
	var db apitypes.Database
	testkit.EventuallyWithin(c.t, hostWait, "database "+id.String()+" is ready", func() bool {
		c.must(http.MethodGet, "/databases/"+id.String(), nil, &db)
		if db.Status.Phase == apitypes.DatabasePhaseFailed {
			c.t.Fatalf("database %s failed: %+v", db.Name, db.Status)
		}
		return db.Status.Phase == apitypes.DatabasePhaseReady
	})
	return db
}

func (c *check) deploy(handler string, dbs ...apitypes.Database) (app string, functions []string) {
	c.t.Helper()
	var archive bytes.Buffer
	w := zip.NewWriter(&archive)
	f, err := w.Create("client.py")
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := io.WriteString(f, clientSource); err != nil {
		c.t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		c.t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	digest := hex.EncodeToString(sum[:])
	for attempt := 0; ; attempt++ {
		var up apitypes.SourceUpload
		c.must(http.MethodPost, "/sources", apitypes.SourceUploadRequest{Sha256: digest, SizeBytes: int64(archive.Len())}, &up)
		if up.Present {
			break
		}
		if attempt == 1 {
			c.t.Fatal("the source is not stored after its upload")
		}
		req, err := http.NewRequestWithContext(c.t.Context(), string(up.Upload.Method), up.Upload.Url, bytes.NewReader(archive.Bytes()))
		if err != nil {
			c.t.Fatal(err)
		}
		for k, v := range up.Upload.Headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			c.t.Fatalf("upload the source: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			c.t.Fatalf("upload the source: %s", resp.Status)
		}
	}
	app = "dbcheck_" + c.run
	if c.app == "" {
		c.app = app
		c.t.Cleanup(func() {
			if status, reply := c.api(http.MethodDelete, "/apps/"+app, nil, nil); status/100 != 2 {
				c.t.Errorf("delete app %s: %d %s", app, status, reply)
			}
		})
	}
	var specs []apitypes.WorkloadSpec
	for n, db := range dbs {
		name := fmt.Sprintf("client%d", n)
		functions = append(functions, name)
		specs = append(specs, apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindFunction, Name: name, Handler: new("client:" + handler),
			Source: apitypes.SourceRef{Sha256: digest}, Image: apitypes.ImageSpec{PythonVersion: apitypes.N312},
			Resources: apitypes.Resources{CpuMillis: 250, MemoryMib: 256},
			Secrets:   &[]string{db.Connection.UrlSecret}, TimeoutSeconds: new(60),
		})
	}
	c.must(http.MethodPost, "/apps/"+app+"/deployments", apitypes.DeploymentRequest{Workloads: specs}, nil)
	return app, functions
}

type answer struct {
	Host  string   `json:"host"`
	Notes []string `json:"notes"`
}

func (c *check) call(app, function string, db apitypes.Database, note string) (answer, bool) {
	c.t.Helper()
	value, err := json.Marshal(map[string]any{"args": []any{}, "kwargs": map[string]string{"url_secret": db.Connection.UrlSecret, "note": note}})
	if err != nil {
		c.t.Fatal(err)
	}
	input := apitypes.TaskInput{Encoding: apitypes.TaskInputEncodingJson, Value: (*json.RawMessage)(&value)}
	var submitted apitypes.SubmitTasksResponse
	c.must(http.MethodPost, "/apps/"+app+"/workloads/function/"+function+"/tasks", apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{input}}, &submitted)
	id := submitted.Tasks[0].Id.String()
	var task apitypes.Task
	testkit.EventuallyWithin(c.t, hostWait, "task "+id+" ends", func() bool {
		c.must(http.MethodGet, "/tasks/"+id+"?wait_seconds=60", nil, &task)
		return task.Status != apitypes.TaskStatusQueued && task.Status != apitypes.TaskStatusRunning
	})
	if task.Status != apitypes.TaskStatusSucceeded {
		c.t.Logf("task %s on %s: %s %+v", id, db.Name, task.Status, task.Failure)
		return answer{}, false
	}
	var result apitypes.Payload
	c.must(http.MethodGet, "/tasks/"+id+"/result", nil, &result)
	var a answer
	if result.Value == nil || json.Unmarshal(*result.Value, &a) != nil {
		c.t.Fatalf("task %s result: %+v", id, result)
	}
	return a, true
}

func (c *check) mustCall(app, function string, db apitypes.Database, note string) answer {
	c.t.Helper()
	a, ok := c.call(app, function, db, note)
	if !ok {
		c.t.Fatalf("the function could not use %s", db.Name)
	}
	return a
}

func (c *check) engineOutput(db apitypes.Database) string {
	c.t.Helper()
	status, body := c.api(http.MethodGet, "/databases/"+db.Id.String()+"/logs?tail=1000", nil, nil)
	if status != http.StatusOK {
		c.t.Fatalf("logs of %s: %d %s", db.Name, status, body)
	}
	var out strings.Builder
	lines := bufio.NewScanner(strings.NewReader(body))
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		if strings.TrimSpace(lines.Text()) == "" {
			continue
		}
		var entry apitypes.ContainerLogEntry
		if err := json.Unmarshal(lines.Bytes(), &entry); err != nil {
			c.t.Fatalf("log line %q: %v", lines.Text(), err)
		}
		out.WriteString(entry.Data)
		if !strings.HasSuffix(entry.Data, "\n") {
			out.WriteString("\n")
		}
	}
	return out.String()
}

func (c *check) instance(db apitypes.Database) (ec2types.Instance, bool) {
	c.t.Helper()
	out, err := c.ec2.DescribeInstances(c.t.Context(), &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:lazycloud:fleet"), Values: []string{c.fleet}},
		{Name: aws.String("tag:lazycloud:database"), Values: []string{db.Id.String()}},
		{Name: aws.String("instance-state-name"), Values: []string{"pending", "running"}},
	}})
	if err != nil {
		c.t.Fatalf("describe the instance of %s: %v", db.Name, err)
	}
	for _, r := range out.Reservations {
		for _, i := range r.Instances {
			return i, true
		}
	}
	return ec2types.Instance{}, false
}

func TestAWorkloadReachesANewDatabaseByName(t *testing.T) {
	t.Parallel()
	cache := apitypes.Cache
	for _, row := range []struct {
		name, handler string
		request       apitypes.CreateDatabaseRequest
	}{
		{"postgres", "postgres", apitypes.CreateDatabaseRequest{Name: "pg", Engine: new(apitypes.Postgres)}},
		{"valkey", "valkey", apitypes.CreateDatabaseRequest{Name: "kv", Engine: new(apitypes.Valkey)}},
		{"valkey cache", "valkey", apitypes.CreateDatabaseRequest{Name: "cache", Engine: new(apitypes.Valkey), Mode: &cache}},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			c := newCheck(t)
			db := c.create(row.request)
			app, functions := c.deploy(row.handler, db)
			c.mustCall(app, functions[0], db, "first")
			got := c.mustCall(app, functions[0], db, "")
			if got.Host != db.Name+".db.internal" || got.Host != db.Connection.Host || !slices.Equal(got.Notes, []string{"first"}) {
				t.Fatalf("the function read %+v from %s; want the note it wrote, at %s.db.internal", got, db.Connection.Host, db.Name)
			}
		})
	}
}

func TestAStoppedPostgresStartsAgainWithoutCrashRecovery(t *testing.T) {
	t.Parallel()
	c := newCheck(t)
	db := c.create(apitypes.CreateDatabaseRequest{Name: "stop", Engine: new(apitypes.Postgres)})
	app, functions := c.deploy("postgres", db)
	c.mustCall(app, functions[0], db, "kept")
	c.must(http.MethodPost, "/databases/"+db.Id.String()+"/stop", nil, nil)
	testkit.EventuallyWithin(t, hostWait, "the database is stopped", func() bool {
		c.must(http.MethodGet, "/databases/"+db.Id.String(), nil, &db)
		return db.Status.Phase == apitypes.DatabasePhaseStopped
	})
	if out := c.engineOutput(db); !strings.Contains(out, cleanShutdown) {
		t.Fatalf("the stopped engine never said it shut down:\n%s", out)
	}
	c.must(http.MethodPost, "/databases/"+db.Id.String()+"/start", nil, nil)
	db = c.ready(db.Id)
	if got := c.mustCall(app, functions[0], db, ""); !slices.Equal(got.Notes, []string{"kept"}) {
		t.Fatalf("after the start the database holds %v; want the note written before the stop", got.Notes)
	}
	if out := c.engineOutput(db); strings.Contains(out, crashRecovery) {
		t.Fatalf("the start after a stop recovered from a crash:\n%s", out)
	}
}

func TestADatabaseOutlivesItsHost(t *testing.T) {
	t.Parallel()
	c := newCheck(t)
	db := c.create(apitypes.CreateDatabaseRequest{Name: "host", Engine: new(apitypes.Postgres)})
	app, functions := c.deploy("postgres", db)
	c.mustCall(app, functions[0], db, "kept")
	lost, found := c.instance(db)
	if !found {
		t.Fatalf("no running instance of fleet %s is tagged for database %s", c.fleet, db.Id)
	}
	ended := time.Now()
	if _, err := c.ec2.TerminateInstances(t.Context(), &ec2.TerminateInstancesInput{InstanceIds: []string{aws.ToString(lost.InstanceId)}}); err != nil {
		t.Fatalf("terminate %s: %v", aws.ToString(lost.InstanceId), err)
	}
	var got answer
	testkit.EventuallyWithin(t, hostWait, "the database answers from a new host", func() bool {
		now, found := c.instance(db)
		if !found || aws.ToString(now.InstanceId) == aws.ToString(lost.InstanceId) {
			return false
		}
		if zone, was := aws.ToString(now.Placement.AvailabilityZone), aws.ToString(lost.Placement.AvailabilityZone); zone != was {
			t.Fatalf("the new host is in %s; the volume is in %s", zone, was)
		}
		var ok bool
		got, ok = c.call(app, functions[0], db, "")
		return ok
	})
	t.Logf("the database answered %s after its instance was terminated", time.Since(ended).Round(time.Second))
	if !slices.Equal(got.Notes, []string{"kept"}) {
		t.Fatalf("on its new host the database holds %v; want the note written on the lost one", got.Notes)
	}
}

func TestABackupRestoresIntoANewDatabase(t *testing.T) {
	t.Parallel()
	c := newCheck(t)
	db := c.create(apitypes.CreateDatabaseRequest{Name: "src", Engine: new(apitypes.Postgres)})
	app, functions := c.deploy("postgres", db)
	c.mustCall(app, functions[0], db, "before")
	var backup apitypes.DatabaseBackup
	c.must(http.MethodPost, "/databases/"+db.Id.String()+"/backups", nil, &backup)
	testkit.EventuallyWithin(t, hostWait, "the backup is ready", func() bool {
		c.must(http.MethodGet, "/database-backups/"+backup.Id.String(), nil, &backup)
		if backup.State == apitypes.DatabaseBackupStateFailed {
			t.Fatalf("the backup failed: %+v", backup)
		}
		return backup.State == apitypes.DatabaseBackupStateReady
	})
	c.mustCall(app, functions[0], db, "after")
	restored := c.create(apitypes.CreateDatabaseRequest{Name: "copy", RestoreFrom: &backup.Id})
	app, functions = c.deploy("postgres", db, restored)
	if got := c.mustCall(app, functions[1], restored, ""); !slices.Equal(got.Notes, []string{"before"}) || got.Host != restored.Connection.Host {
		t.Fatalf("the restored database holds %+v; want only the note written before the backup", got)
	}
	if out := c.engineOutput(restored); !strings.Contains(out, crashRecovery) {
		t.Fatalf("the restored engine's output hides its recovery:\n%s", out)
	}
	if got := c.mustCall(app, functions[0], db, ""); !slices.Equal(got.Notes, []string{"before", "after"}) {
		t.Fatalf("the original holds %v after the restore; want both notes", got.Notes)
	}
}

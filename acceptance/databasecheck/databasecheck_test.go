//go:build cloudaccount

// Package databasecheck checks managed databases on a running platform
// whose fleet is real EC2: a database reaches ready on a pool host and
// another workload of the workspace reaches it by name, a stop is clean,
// data outlives its host, a resize moves the volume off a host that still
// runs, and a backup restores into a new database. It drives the public
// API only, and ends a database's instance through EC2 as a failed
// machine would. It creates paid hosts, volumes and
// snapshots and deletes what it made; run it only with the owner's approval.
//
// It needs a platform whose presigned upload URLs and TCP edge this machine
// reaches, and:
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
//	go test -tags cloudaccount -count=1 -timeout 60m -v ./acceptance/databasecheck
package databasecheck

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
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
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/pick"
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

// sizes are the names of the sizes the platform sells, smallest first.
func (c *check) sizes() []string {
	c.t.Helper()
	var options apitypes.DatabaseOptions
	c.must(http.MethodGet, "/databases/options", nil, &options)
	if len(options.Sizes) < 2 {
		c.t.Fatalf("the platform sells the sizes %+v; a resize needs two", options.Sizes)
	}
	names := make([]string, len(options.Sizes))
	for n, size := range options.Sizes {
		names[n] = size.Name
	}
	return names
}

func (c *check) create(request apitypes.CreateDatabaseRequest) apitypes.Database {
	c.t.Helper()
	request.Name = request.Name + "-" + c.run
	request.Size = c.sizes()[0]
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
			c.t.Fatalf("database %s failed: %s: %s", db.Name, pick.Value(db.Status.Reason), pick.Value(db.Status.Message))
		}
		return db.Status.Phase == apitypes.DatabasePhaseReady
	})
	return db
}

func (c *check) deploy(handler string, dbs ...apitypes.Database) (app string, functions []string) {
	c.t.Helper()
	var made []function
	for n, db := range dbs {
		name := fmt.Sprintf("client%d", n)
		functions = append(functions, name)
		made = append(made, function{name: name, handler: handler, timeout: time.Minute, secrets: []string{urlSecret(db)}})
	}
	return c.release(made...), functions
}

func urlSecret(db apitypes.Database) string {
	return databases.SecretsOf(db.Name, databases.DefaultCredential).URL
}

type function struct {
	name, handler string
	timeout       time.Duration
	secrets       []string
}

func (c *check) release(functions ...function) (app string) {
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
	for _, f := range functions {
		spec := apitypes.WorkloadSpec{
			Kind: apitypes.WorkloadKindFunction, Name: f.name, Handler: new("client:" + f.handler),
			Source: apitypes.SourceRef{Sha256: digest}, Image: apitypes.ImageSpec{PythonVersion: apitypes.N312},
			Resources: apitypes.Resources{CpuMillis: 250, MemoryMib: 256}, TimeoutSeconds: new(int(f.timeout.Seconds())),
		}
		if f.secrets != nil {
			spec.Secrets = &f.secrets
		}
		specs = append(specs, spec)
	}
	c.must(http.MethodPost, "/apps/"+app+"/deployments", apitypes.DeploymentRequest{Workloads: specs}, nil)
	return app
}

type answer struct {
	Host  string   `json:"host"`
	Notes []string `json:"notes"`
}

func (c *check) call(app, function string, db apitypes.Database, note string) (answer, bool) {
	c.t.Helper()
	var a answer
	ok := c.result(c.submit(app, function, map[string]string{"url_secret": urlSecret(db), "note": note}), &a)
	return a, ok
}

func (c *check) submit(app, function string, kwargs any) (task string) {
	c.t.Helper()
	value, err := json.Marshal(map[string]any{"args": []any{}, "kwargs": kwargs})
	if err != nil {
		c.t.Fatal(err)
	}
	input := apitypes.TaskInput{Encoding: apitypes.TaskInputEncodingJson, Value: (*json.RawMessage)(&value)}
	var submitted apitypes.SubmitTasksResponse
	c.must(http.MethodPost, "/apps/"+app+"/workloads/function/"+function+"/tasks", apitypes.SubmitTasksRequest{Inputs: []apitypes.TaskInput{input}}, &submitted)
	return submitted.Tasks[0].Id.String()
}

func (c *check) result(id string, out any) bool {
	c.t.Helper()
	var task apitypes.Task
	testkit.EventuallyWithin(c.t, hostWait, "task "+id+" ends", func() bool {
		c.must(http.MethodGet, "/tasks/"+id+"?wait_seconds=60", nil, &task)
		return task.Status != apitypes.TaskStatusQueued && task.Status != apitypes.TaskStatusRunning
	})
	if task.Status != apitypes.TaskStatusSucceeded {
		c.t.Logf("task %s: %s %+v", id, task.Status, task.Failure)
		return false
	}
	var result apitypes.Payload
	c.must(http.MethodGet, "/tasks/"+id+"/result", nil, &result)
	if result.Value == nil || json.Unmarshal(*result.Value, out) != nil {
		c.t.Fatalf("task %s result: %+v", id, result)
	}
	return true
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

// instance is the running instance the database's volume is attached to.
// Pool hosts carry no tag of the databases they run.
func (c *check) instance(db apitypes.Database) (ec2types.Instance, bool) {
	c.t.Helper()
	volumes, err := c.ec2.DescribeVolumes(c.t.Context(), &ec2.DescribeVolumesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:lazycloud:fleet"), Values: []string{c.fleet}},
		{Name: aws.String("tag:lazycloud:database"), Values: []string{db.Id.String()}},
	}})
	if err != nil {
		c.t.Fatalf("describe the volume of %s: %v", db.Name, err)
	}
	var ids []string
	for _, v := range volumes.Volumes {
		for _, a := range v.Attachments {
			if a.State == ec2types.VolumeAttachmentStateAttached || a.State == ec2types.VolumeAttachmentStateAttaching {
				ids = append(ids, aws.ToString(a.InstanceId))
			}
		}
	}
	if len(ids) == 0 {
		return ec2types.Instance{}, false
	}
	out, err := c.ec2.DescribeInstances(c.t.Context(), &ec2.DescribeInstancesInput{InstanceIds: ids, Filters: []ec2types.Filter{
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

func (c *check) synced(id uuid.UUID) apitypes.Database {
	c.t.Helper()
	return c.syncedAnd(id, "", func(apitypes.Database) bool { return true })
}

func (c *check) syncedAnd(id uuid.UUID, what string, also func(apitypes.Database) bool) apitypes.Database {
	c.t.Helper()
	var db apitypes.Database
	testkit.EventuallyWithin(c.t, hostWait, "database "+id.String()+" is in sync with a streaming standby"+what, func() bool {
		db = apitypes.Database{}
		c.must(http.MethodGet, "/databases/"+id.String(), nil, &db)
		if db.Status.Phase == apitypes.DatabasePhaseFailed {
			c.t.Fatalf("database %s failed: %s: %s", db.Name, pick.Value(db.Status.Reason), pick.Value(db.Status.Message))
		}
		if db.Status.Phase != apitypes.DatabasePhaseReady || db.SyncState == nil || *db.SyncState != apitypes.Sync || db.Nodes == nil {
			return false
		}
		var primaries, standbys int
		for _, n := range *db.Nodes {
			switch {
			case n.Phase == apitypes.DatabasePhaseReady && n.Role == apitypes.Primary:
				primaries++
			case n.Phase == apitypes.DatabasePhaseReady && n.Role == apitypes.Standby && n.Streaming != nil && *n.Streaming:
				standbys++
			}
		}
		return len(*db.Nodes) == 2 && primaries == 1 && standbys == 1 && also(db)
	})
	return db
}

func (c *check) outside(what, secret, note string, store bool) []string {
	c.t.Helper()
	var held apitypes.SecretValue
	c.must(http.MethodGet, "/secrets/"+secret+"/value", nil, &held)
	var notes []string
	read := func() error {
		ctx, cancel := context.WithTimeout(c.t.Context(), time.Minute)
		defer cancel()
		conn, err := pgx.Connect(ctx, held.Value)
		if err != nil {
			return fmt.Errorf("connect: %w", err)
		}
		defer func() { _ = conn.Close(ctx) }()
		if _, encrypted := conn.PgConn().Conn().(*tls.Conn); !encrypted {
			c.t.Fatalf("the connection to the URL in %s is not over TLS", secret)
		}
		if store {
			if _, err := conn.Exec(ctx, "create table if not exists outside_notes (id bigserial primary key, body text unique)"); err != nil {
				return fmt.Errorf("create the notes: %w", err)
			}
			if _, err := conn.Exec(ctx, "insert into outside_notes (body) values ($1) on conflict do nothing", note); err != nil {
				return fmt.Errorf("store the note: %w", err)
			}
		}
		rows, err := conn.Query(ctx, "select body from outside_notes order by id")
		if err != nil {
			return fmt.Errorf("read the notes: %w", err)
		}
		if notes, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("read the notes: %w", err)
		}
		return nil
	}
	testkit.EventuallyWithin(c.t, hostWait, what, func() bool {
		if err := read(); err != nil {
			c.t.Logf("the URL in %s: %v", secret, err)
			return false
		}
		return slices.Contains(notes, note)
	})
	return notes
}

func (c *check) terminate(instance ec2types.Instance) time.Time {
	c.t.Helper()
	id := aws.ToString(instance.InstanceId)
	at := time.Now()
	if _, err := c.ec2.TerminateInstances(c.t.Context(), &ec2.TerminateInstancesInput{InstanceIds: []string{id}}); err != nil {
		c.t.Fatalf("terminate %s: %v", id, err)
	}
	testkit.EventuallyWithin(c.t, hostWait, "EC2 reports "+id+" terminated", func() bool {
		return c.instanceState(id) == ec2types.InstanceStateNameTerminated
	})
	return at
}

type run struct {
	URLSecret string `json:"url_secret"`
	Run       string `json:"run"`
	Stop      bool   `json:"stop,omitempty"`
}

type span struct {
	First int64   `json:"first"`
	Last  int64   `json:"last"`
	Began float64 `json:"began"`
	Ended float64 `json:"ended"`
}

type stored struct {
	Host    string     `json:"host"`
	Written [][2]int64 `json:"written"`
}

func (s stored) highest() int64 {
	if len(s.Written) == 0 {
		return 0
	}
	return s.Written[len(s.Written)-1][1]
}

func (s stored) holds(w span) bool {
	return slices.ContainsFunc(s.Written, func(held [2]int64) bool { return held[0] <= w.First && w.Last <= held[1] })
}

func (c *check) read(what, app string, from run, done func(stored) bool) stored {
	c.t.Helper()
	var got stored
	testkit.EventuallyWithin(c.t, hostWait, what, func() bool {
		got = stored{}
		return c.result(c.submit(app, "reader", from), &got) && done(got)
	})
	return got
}

func anyStored(stored) bool { return true }

func (c *check) confirmed(app, writer string, writes run, mark int64, since string) []span {
	c.t.Helper()
	stop := writes
	stop.Stop = true
	c.read("the writer is told to stop", app, stop, anyStored)
	var report struct {
		Confirmed []span `json:"confirmed"`
	}
	if !c.result(writer, &report) {
		c.t.Fatalf("the writer did not report the writes it had confirmed")
	}
	confirmed := report.Confirmed
	if len(confirmed) == 0 || confirmed[len(confirmed)-1].Last <= mark {
		c.t.Fatalf("no write numbered after %d was confirmed once %s: %+v", mark, since, confirmed)
	}
	kept := c.read("the database lists what it holds", app, writes, anyStored)
	if missing := slices.DeleteFunc(slices.Clone(confirmed), kept.holds); len(missing) > 0 {
		c.t.Fatalf("once %s the database lacks confirmed writes %+v; it holds %v", since, missing, kept.Written)
	}
	return confirmed
}

func seconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second)).Round(time.Millisecond)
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
			if got.Host != db.Name+".db.internal" || !slices.Equal(got.Notes, []string{"first"}) {
				t.Fatalf("the function read %+v; want the note it wrote, at %s.db.internal", got, db.Name)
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
		t.Fatalf("no running instance of fleet %s holds the volume of database %s", c.fleet, db.Id)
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

func (c *check) volume(db apitypes.Database) ec2types.Volume {
	c.t.Helper()
	out, err := c.ec2.DescribeVolumes(c.t.Context(), &ec2.DescribeVolumesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:lazycloud:fleet"), Values: []string{c.fleet}},
		{Name: aws.String("tag:lazycloud:database"), Values: []string{db.Id.String()}},
	}})
	if err != nil {
		c.t.Fatalf("describe the volume of %s: %v", db.Name, err)
	}
	if len(out.Volumes) != 1 {
		c.t.Fatalf("EC2 holds %d volumes tagged for %s, want one", len(out.Volumes), db.Name)
	}
	return out.Volumes[0]
}

func (c *check) instanceState(id string) ec2types.InstanceStateName {
	c.t.Helper()
	out, err := c.ec2.DescribeInstances(c.t.Context(), &ec2.DescribeInstancesInput{InstanceIds: []string{id}})
	if err != nil {
		c.t.Fatalf("describe %s: %v", id, err)
	}
	for _, r := range out.Reservations {
		for _, i := range r.Instances {
			if i.State != nil {
				return i.State.Name
			}
		}
	}
	return ""
}

func TestADatabaseWithoutAStandbyResizedOntoAnotherHostMovesItsVolumeWhileTheOldHostRuns(t *testing.T) {
	t.Parallel()
	c := newCheck(t)
	db := c.create(apitypes.CreateDatabaseRequest{Name: "move", Engine: new(apitypes.Postgres)})
	app, functions := c.deploy("postgres", db)
	c.mustCall(app, functions[0], db, "kept")
	old, found := c.instance(db)
	if !found {
		t.Fatalf("no running instance of fleet %s holds the volume of database %s", c.fleet, db.Id)
	}
	oldID := aws.ToString(old.InstanceId)
	// The host bought for the smallest size has no room for the largest.
	sizes := c.sizes()
	larger := sizes[len(sizes)-1]
	moving := time.Now()
	c.must(http.MethodPatch, "/databases/"+db.Id.String(), apitypes.UpdateDatabaseRequest{Size: &larger}, nil)

	var detached time.Duration
	testkit.EventuallyWithin(t, hostWait, "the volume leaves instance "+oldID, func() bool {
		v := c.volume(db)
		if slices.ContainsFunc(v.Attachments, func(a ec2types.VolumeAttachment) bool { return aws.ToString(a.InstanceId) == oldID }) {
			return false
		}
		switch state := c.instanceState(oldID); state {
		case ec2types.InstanceStateNamePending, ec2types.InstanceStateNameRunning, ec2types.InstanceStateNameStopping, ec2types.InstanceStateNameStopped:
		default:
			t.Fatalf("the volume left instance %s only once it was %s; want it detached while the instance still ran", oldID, state)
		}
		detached = time.Since(moving)
		return true
	})
	var got answer
	testkit.EventuallyWithin(t, hostWait, "the resized database answers from a new host", func() bool {
		c.must(http.MethodGet, "/databases/"+db.Id.String(), nil, &db)
		now, found := c.instance(db)
		if db.Size != larger || db.Status.Phase != apitypes.DatabasePhaseReady || !found || aws.ToString(now.InstanceId) == oldID {
			return false
		}
		var ok bool
		got, ok = c.call(app, functions[0], db, "")
		return ok
	})
	t.Logf("the volume left the running host %s after the resize and the database answered after %s",
		detached.Round(time.Second), time.Since(moving).Round(time.Second))
	if !slices.Equal(got.Notes, []string{"kept"}) {
		t.Fatalf("on its new host the database holds %v; want the note written on the old one", got.Notes)
	}
	if out := c.engineOutput(db); !strings.Contains(out, cleanShutdown) || strings.Contains(out, crashRecovery) {
		t.Fatalf("the engine did not shut down cleanly before its volume moved, or recovered from a crash after:\n%s", out)
	}
}

func TestADatabaseWithHighAvailabilityKeepsConfirmedWritesThroughLosingEitherNodeAndAResize(t *testing.T) {
	t.Parallel()
	c := newCheck(t)
	db := c.synced(c.create(apitypes.CreateDatabaseRequest{Name: "pair", Engine: new(apitypes.Postgres), HighAvailability: new(true), Public: new(true)}).Id)
	if nodes := *db.Nodes; nodes[0].Zone == nil || nodes[1].Zone == nil || *nodes[0].Zone == *nodes[1].Zone {
		t.Fatalf("the database's nodes are in zones %v and %v, want two different zones", nodes[0].Zone, nodes[1].Zone)
	}
	names := databases.SecretsOf(db.Name, databases.DefaultCredential)
	url, readURL := names.URL, names.ReadURL
	var owner apitypes.DatabaseCredential
	c.must(http.MethodGet, "/databases/"+db.Id.String()+"/credentials/default", nil, &owner)
	if db.PublicHost == nil || owner.UrlSecret == nil || owner.ReadUrlSecret == nil {
		t.Fatalf("the public database names no public host, or its default credential no secrets for its public addresses: %+v %+v", db, owner)
	}
	publicHost, publicURL := *db.PublicHost, *owner.UrlSecret
	outside := []string{"new"}
	c.outside("the database stores a note sent to its public address", publicURL, outside[0], true)
	c.outside("the public read address returns that note", *owner.ReadUrlSecret, outside[0], false)
	app := c.release(
		function{name: "writer", handler: "write", timeout: 4 * hostWait, secrets: []string{url}},
		function{name: "reader", handler: "written", timeout: time.Minute, secrets: []string{url, readURL}},
	)
	for _, role := range []string{"primary", "standby"} {
		writes := run{URLSecret: url, Run: role}
		writer := c.submit(app, "writer", writes)
		before := c.read("the read address returns a row written through the primary address", app, run{URLSecret: readURL, Run: role},
			func(s stored) bool { return s.highest() > 0 })
		if before.Host != db.Name+"-ro.db.internal" {
			t.Fatalf("the read secret names %s; the database's read host is %s-ro.db.internal", before.Host, db.Name)
		}
		instance, found := c.instance(db)
		if !found {
			t.Fatalf("no running instance of fleet %s holds the volume of database %s", c.fleet, db.Id)
		}
		killed := c.terminate(instance)
		mark := c.read("the database answers without its "+role+"'s instance", app, writes, anyStored).highest()
		c.read("a write numbered after the loss of the "+role+" is stored", app, writes, func(s stored) bool { return s.highest() > mark })
		confirmed := c.confirmed(app, writer, writes, mark, "the "+role+"'s instance was gone")
		if role == "primary" && !slices.ContainsFunc(confirmed[1:], func(w span) bool { return w.First > before.highest() }) {
			t.Fatalf("the writer's connection outlived the primary's instance, so the terminated instance was not the primary's: %+v", confirmed)
		}
		killedAt := float64(killed.UnixNano()) / float64(time.Second)
		if n := slices.IndexFunc(confirmed[1:], func(w span) bool { return w.Began > killedAt }); n < 0 {
			t.Logf("no write failed after the %s's instance was terminated", role)
		} else {
			t.Logf("after the %s's instance was terminated the first write to follow a failed one was confirmed %s later; the writer went %s without a confirmed write",
				role, seconds(confirmed[n+1].Began-killedAt), seconds(confirmed[n+1].Began-confirmed[n].Ended))
		}
		outside = append(outside, "without its "+role)
		if got := c.outside("the same public address stores a note after the loss of the "+role, publicURL, outside[len(outside)-1], true); !slices.Equal(got, outside) {
			t.Fatalf("after the loss of the %s the public address holds the notes %v; want %v", role, got, outside)
		}
		if db = c.synced(db.Id); db.PublicHost == nil || *db.PublicHost != publicHost {
			t.Fatalf("after the loss of the %s the database's public host is %v; want %s kept", role, db.PublicHost, publicHost)
		}
	}

	writes := run{URLSecret: url, Run: "resize"}
	writer := c.submit(app, "writer", writes)
	c.read("a write made before the resize is stored", app, writes, func(s stored) bool { return s.highest() > 0 })
	primary := db.WorkloadId
	larger := c.sizes()[1]
	c.must(http.MethodPatch, "/databases/"+db.Id.String(), apitypes.UpdateDatabaseRequest{Size: &larger}, nil)
	db = c.syncedAnd(db.Id, " at its new size, its nodes' roles exchanged", func(d apitypes.Database) bool { return d.Size == larger && d.WorkloadId != primary })
	mark := c.read("the resized database answers", app, writes, anyStored).highest()
	c.read("a write numbered after the switchover is stored", app, writes, func(s stored) bool { return s.highest() > mark })
	c.confirmed(app, writer, writes, mark, "the database switched over to its new size")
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
	if got := c.mustCall(app, functions[1], restored, ""); !slices.Equal(got.Notes, []string{"before"}) || got.Host != restored.Name+".db.internal" {
		t.Fatalf("the restored database holds %+v; want only the note written before the backup", got)
	}
	if out := c.engineOutput(restored); !strings.Contains(out, crashRecovery) {
		t.Fatalf("the restored engine's output hides its recovery:\n%s", out)
	}
	if got := c.mustCall(app, functions[0], db, ""); !slices.Equal(got.Notes, []string{"before", "after"}) {
		t.Fatalf("the original holds %v after the restore; want both notes", got.Notes)
	}
}

type access struct {
	SignedIn bool `json:"signed_in"`
	Read     bool `json:"read"`
	Wrote    bool `json:"wrote"`
}

func (c *check) secretValue(name string) string {
	c.t.Helper()
	var held apitypes.SecretValue
	c.must(http.MethodGet, "/secrets/"+name+"/value", nil, &held)
	return held.Value
}

func (c *check) credentialReady(db apitypes.Database, name string) {
	c.t.Helper()
	testkit.EventuallyWithin(c.t, hostWait, "credential "+name+" is ready", func() bool {
		var got apitypes.DatabaseCredential
		c.must(http.MethodGet, "/databases/"+db.Id.String()+"/credentials/"+name, nil, &got)
		if got.State == apitypes.CredentialFailed {
			c.t.Fatalf("credential %s failed: %s", name, pick.Value(got.Message))
		}
		return got.State == apitypes.CredentialReady
	})
}

func TestACredentialSignsInWithItsAccessUntilItIsRotatedOrDeleted(t *testing.T) {
	t.Parallel()
	for _, engine := range []apitypes.DatabaseEngine{apitypes.Postgres, apitypes.Valkey} {
		t.Run(string(engine), func(t *testing.T) {
			t.Parallel()
			c := newCheck(t)
			db := c.create(apitypes.CreateDatabaseRequest{Name: "creds", Engine: new(engine), HighAvailability: new(true)})
			app := c.release(function{name: "access", handler: "access", timeout: time.Minute})
			tries := func(what, url string, want access) {
				t.Helper()
				testkit.EventuallyWithin(t, hostWait, what, func() bool {
					var got access
					return c.result(c.submit(app, "access", map[string]string{"url": url, "engine": string(engine)}), &got) && got == want
				})
			}
			owner := databases.SecretsOf(db.Name, databases.DefaultCredential)
			tries("the default credential reads and writes", c.secretValue(owner.URL), access{SignedIn: true, Read: true, Wrote: true})

			path := "/databases/" + db.Id.String() + "/credentials/reader"
			c.must(http.MethodPost, "/databases/"+db.Id.String()+"/credentials",
				apitypes.CreateDatabaseCredentialRequest{Name: "reader", Access: new(apitypes.CredentialReadOnly)}, nil)
			c.credentialReady(db, "reader")
			reader := databases.SecretsOf(db.Name, "reader")
			first := c.secretValue(reader.URL)
			tries("a read-only credential reads and cannot write", first, access{SignedIn: true, Read: true})
			tries("the replica knows the read-only credential", c.secretValue(reader.ReadURL), access{SignedIn: true, Read: true})

			c.must(http.MethodPost, path+"/rotate", nil, nil)
			c.credentialReady(db, "reader")
			second, secondRead := c.secretValue(reader.URL), c.secretValue(reader.ReadURL)
			tries("the rotated password signs in", second, access{SignedIn: true, Read: true})
			tries("the password before the rotation is refused", first, access{})

			c.must(http.MethodDelete, path, nil, nil)
			tries("the deleted credential is refused at the primary", second, access{})
			tries("the deleted credential is refused at the replica", secondRead, access{})
		})
	}
}

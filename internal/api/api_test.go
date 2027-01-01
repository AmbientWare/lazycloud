package api_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oapi-codegen/nullable"

	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/databases"
	"github.com/AmbientWare/lazycloud/internal/databases/databasestest"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/identity/identitytest"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/notifications"
	"github.com/AmbientWare/lazycloud/internal/observability"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const (
	dashboardURL  = "https://dashboard.test"
	webhookSecret = "whsec_dGVzdC13ZWJob29rLXNlY3JldC1rZXk="
)

// Closing any httptest server closes the default transport's connections,
// also under another test's request.
var client = &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()}

type env struct {
	t            *testing.T
	pool         *pgxpool.Pool
	url          string
	handler      http.Handler
	execution    *execution.Execution
	edge         *edge.Edge
	compute      *compute.Compute
	identity     *identity.Identity
	workos       *identitytest.WorkOS
	owner        string
	outsider     string
	distDir      string
	containerAPI http.Handler
	secrets      *secrets.Secrets
	storage      *storage.Storage
	engines      *databasestest.Fleet
	warnings     *warnings
}

var (
	document   *openapi3.T
	operations routers.Router
)

func TestMain(m *testing.M) {
	var err error
	if document, err = api.GetSpec(); err != nil {
		panic(err)
	}
	if operations, err = gorillamux.NewRouter(document); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func newEnv(t *testing.T) *env { return newEnvIn(t, nil) }

func newFleetEnv(t *testing.T) *env { return newEnvIn(t, new(databasestest.ComputeFleet())) }

func newEnvIn(t *testing.T, cloud *compute.Fleet) *env {
	t.Helper()
	ctx := t.Context()
	pool := dbtest.New(t)
	listener := database.NewListener(pool, slog.New(slog.DiscardHandler), api.Channels()...)
	runCtx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { _ = listener.Run(runCtx) })
	changes, err := observability.NewChanges(pool, observability.DefaultChangesConfig(), nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	probe, _, err := changes.Subscribe(identity.WorkspaceID{}, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = changes.Run(runCtx) })
	t.Cleanup(func() { stop(); wg.Wait() })
	select {
	case <-probe.Reset():
		probe.Close()
	case <-time.After(testkit.WaitLimit):
		t.Fatal("the change hub did not start listening")
	}

	wos := identitytest.NewWorkOS(t, dashboardURL)
	id := identity.NewIdentity(pool, identity.Config{PublicURL: dashboardURL, WorkOS: identity.WorkOSConfig{
		ClientID: identitytest.ClientID, APIKey: identitytest.APIKey, APIURL: wos.URL,
	}})
	e := execution.NewExecution(pool)
	computeConfig := compute.Config{InstallURL: "https://install.test", ServerAddress: "hosts.test:443"}
	fleet := cloud != nil
	if fleet {
		computeConfig.Fleet = *cloud
	}
	comp := compute.NewCompute(pool, e, computeConfig)
	dist := t.TempDir()
	logged := &warnings{}
	logger := slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	bill := billing.NewBilling(pool, billing.Config{PublicURL: dashboardURL}, logger)
	_, podTicketSigner, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	edges, err := edge.NewEdge(pool, id, e, listener, edge.Config{URL: "https://lazycloud.test", TCPURL: tcpURL, SessionPool: pool, FailureCheckInterval: edge.FailureCheckInterval, RequestFlush: 50 * time.Millisecond, MissReloadInterval: edge.MissReloadInterval, PodTicketKey: podTicketSigner}, logger)
	if err != nil {
		t.Fatal(err)
	}
	storeConfig := storagetest.Config(t)
	var engines *databasestest.Fleet
	if fleet {
		engines = &databasestest.Fleet{T: t, Pool: pool}
		storeConfig.BlockVolumes, engines.EC2 = databasestest.BlockVolumes(t)
	}
	store := storage.NewStorage(pool, storeConfig, comp)
	e.RemoveArchive = store.DeleteSnapshot
	if fleet {
		engines.Storage = store
	}
	secretStore := secretstest.New(t, pool)
	im, err := images.NewImages(pool, e, secretStore, store, images.Config{
		Registry: "registry.example.com", Repository: "lazycloud", PlatformTransferBackoff: images.PlatformTransferBackoff,
	})
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := edge.ParseTCPAddress(tcpURL)
	if err != nil {
		t.Fatal(err)
	}
	databaseConfig := databases.DefaultConfig()
	databaseConfig.Public = &tcp
	owners := api.Owners{
		Identity: id, Control: control.NewControl(pool), Storage: store,
		Execution: e, Notifications: notifications.NewNotifications(pool, nil, logger), Listener: listener, Billing: bill,
		Images:        im,
		Observability: observability.NewObservability(pool, nil, logger), Changes: changes,
		Compute: comp, Schedules: schedules.NewSchedules(pool, e), Edge: edges, Webhooks: callbacks.NewWebhooks(pool), Secrets: secretStore,
		Databases: databases.NewDatabases(pool, store, comp, e, secretStore, databaseConfig),
		SSH:       execution.NewSSHKeys(pool, secretStore),
	}
	cfg := api.Config{PublicURL: dashboardURL, ResendWebhookSecret: webhookSecret, ClientReleaseVersion: "9.9.9", AgentDistDir: dist}
	handler, err := api.NewHandler(document, owners, cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	containerAPI, err := api.NewContainerHandler(document, owners, cfg, logger)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	for _, email := range []string{"owner@example.com", "outsider@example.com"} {
		user, err := id.CreateUser(ctx, email, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bill.SetComplimentary(ctx, uuid.UUID(user), true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := id.CreateWorkspace(ctx, "acme", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	owner, err := id.CreateToken(ctx, "owner@example.com", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	outsider, err := id.CreateToken(ctx, "outsider@example.com", "", "test")
	if err != nil {
		t.Fatal(err)
	}
	return &env{
		t: t, pool: pool, url: server.URL, handler: handler, execution: e, edge: edges, compute: comp, identity: id, workos: wos, owner: owner, outsider: outsider,
		distDir: dist, containerAPI: containerAPI, secrets: secretStore, storage: store, engines: engines, warnings: logged,
	}
}

type warnings struct {
	mu   sync.Mutex
	text strings.Builder
}

func (w *warnings) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text.Write(p)
}

func (w *warnings) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.text.String()
}

func (e *env) do(method, path, token string, body any, out any) int {
	e.t.Helper()
	resp, err := e.send(method, path, token, body, nil)
	if err != nil {
		e.t.Error(err)
		return 0
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Error(err)
		return 0
	}
	e.checkContract(resp, data)
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			e.t.Errorf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return resp.StatusCode
}

func (e *env) checkContract(resp *http.Response, body []byte) {
	e.t.Helper()
	route, params, err := operations.FindRoute(resp.Request)
	if err != nil {
		return
	}
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: resp.Request, PathParams: params, Route: route},
		Status:                 resp.StatusCode, Header: resp.Header,
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	input.SetBodyBytes(body)
	if err := openapi3filter.ValidateResponse(e.t.Context(), input); err != nil {
		e.t.Errorf("%s %s answered %d outside the contract: %v\n%s", resp.Request.Method, resp.Request.URL.Path, resp.StatusCode, err, body)
	}
}

func (e *env) send(method, path, token string, body any, header http.Header) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, reader)
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		req.Header[name] = values
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return client.Do(req)
}

func (e *env) deploy() apitypes.Deployment {
	e.t.Helper()
	return e.deployApp("reports")
}

func (e *env) deployApp(app string) apitypes.Deployment {
	e.t.Helper()
	archive := make([]byte, 512)
	_, _ = rand.Read(archive)
	sum := sha256.Sum256(archive)
	digest := hex.EncodeToString(sum[:])
	var upload apitypes.SourceUpload
	if status := e.do("POST", "/v1/workspaces/acme/sources", e.owner,
		apitypes.SourceUploadRequest{Sha256: digest, SizeBytes: int64(len(archive)), Files: 1, UnpackedBytes: 512}, &upload); status != 200 || upload.Upload == nil {
		e.t.Fatalf("source upload: %d %+v", status, upload)
	}
	req, err := http.NewRequestWithContext(e.t.Context(), string(upload.Upload.Method), upload.Upload.Url, bytes.NewReader(archive))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range upload.Upload.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		e.t.Fatalf("put source: %v %v", resp, err)
	}
	_ = resp.Body.Close()
	if status := e.do("POST", "/v1/workspaces/acme/sources", e.owner,
		apitypes.SourceUploadRequest{Sha256: digest, SizeBytes: int64(len(archive)), Files: 1, UnpackedBytes: 512}, &upload); status != 200 || !upload.Present {
		e.t.Fatalf("source registration: %d %+v", status, upload)
	}
	spec := apitypes.WorkloadSpec{
		Kind: apitypes.WorkloadKindFunction, Name: "summarize_sales", Runtime: new(apitypes.Python), Handler: new("reports:summarize_sales"),
		Source: apitypes.SourceRef{Sha256: digest}, Image: apitypes.ImageSpec{PythonVersion: new(apitypes.N312)},
		Resources: apitypes.Resources{CpuMillis: 1000, MemoryMib: 512},
		ClientContract: &apitypes.ClientContract{
			Parameters: []apitypes.ClientParameter{
				{Name: "month", JsonSchema: json.RawMessage(`{"type":"string"}`), Kind: apitypes.Either, Required: true},
				{Name: "region", JsonSchema: json.RawMessage(`{"type":["string","null"],"default":null}`), Kind: apitypes.Either, Default: nullable.NewNullNullable[json.RawMessage]()},
			},
			ReturnSchema: json.RawMessage(`{}`),
		},
	}
	var d apitypes.Deployment
	if status := e.do("POST", "/v1/workspaces/acme/apps/"+app+"/deployments", e.owner,
		apitypes.DeploymentRequest{Workloads: []apitypes.WorkloadSpec{spec}}, &d); status != 200 || len(d.Releases) != 1 {
		e.t.Fatalf("deploy: %d %+v", status, d)
	}
	return d
}

func (e *env) token(email string, admin bool) string {
	e.t.Helper()
	if _, err := e.identity.CreateUser(e.t.Context(), email, admin); err != nil {
		e.t.Fatal(err)
	}
	token, err := e.identity.CreateToken(e.t.Context(), email, "", "test")
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

func TestAuthenticationAuthorizationAndValidation(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var apiErr apitypes.Error
	if status := e.do("GET", "/v1/me", "", nil, &apiErr); status != 401 || apiErr.Code != apitypes.Unauthenticated {
		t.Fatalf("no token: %d %+v", status, apiErr)
	}
	if status := e.do("GET", "/v1/me", "lc_forged", nil, &apiErr); status != 401 {
		t.Fatalf("unknown token: %d", status)
	}
	var me apitypes.Me
	if status := e.do("GET", "/v1/me", e.owner, nil, &me); status != 200 || len(me.Workspaces) != 1 || me.User.Email != "owner@example.com" {
		t.Fatalf("me: %d %+v", status, me)
	}
	path := "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales"
	if status := e.do("GET", path, e.outsider, nil, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
		t.Fatalf("outsider: %d %+v", status, apiErr)
	}
	if status := e.do("GET", path, e.owner, nil, &apiErr); status != 404 || apiErr.Code != apitypes.NotFound {
		t.Fatalf("missing workload: %d %+v", status, apiErr)
	}
	if status := e.do("GET", "/v1/workspaces/acme/apps/reports/workloads/web/missing/invoke/", e.owner, nil, &apiErr); status != 404 || apiErr.Code != apitypes.NotFound {
		t.Fatalf("a call to a missing app: %d %+v", status, apiErr)
	}
	if status := e.do("POST", "/v1/workspaces/acme/sources", e.owner,
		map[string]any{"sha256": "XYZ", "size_bytes": 10, "files": 1, "unpacked_bytes": 10}, &apiErr); status != 400 || apiErr.Code != apitypes.InvalidRequest {
		t.Fatalf("bad digest: %d %+v", status, apiErr)
	}
	if status := e.do("POST", "/v1/workspaces/acme/sources", e.owner, apitypes.SourceUploadRequest{
		Sha256: strings.Repeat("a", 64), SizeBytes: 10, Files: 1, UnpackedBytes: hostproto.MaxUnpackedSource + 1,
	}, &apiErr); status != 400 || apiErr.Code != apitypes.InvalidRequest {
		t.Fatalf("a source no host unpacks: %d %+v", status, apiErr)
	}
	if status := e.do("POST", "/v1/tokens", e.owner,
		map[string]any{"name": "ci", "expires_in_days": 1}, &apiErr); status != 400 || apiErr.Code != apitypes.InvalidRequest {
		t.Fatalf("a token request with a field the contract does not name: %d %+v", status, apiErr)
	}
}

func TestARequestMayNameEveryContainerAPlanAllows(t *testing.T) {
	t.Parallel()
	schemas := document.Components.Schemas
	bounds := map[string]*float64{
		"Autoscaler.min_containers": schemas["Autoscaler"].Value.Properties["min_containers"].Value.Max,
		"Autoscaler.max_containers": schemas["Autoscaler"].Value.Properties["max_containers"].Value.Max,
		"ScaleRequest.containers":   schemas["ScaleRequest"].Value.Properties["containers"].Value.Max,
	}
	for _, plan := range billing.Plans() {
		for field, bound := range bounds {
			if allowed := plan.Entitlements.MaxCPUContainers; bound != nil && float64(allowed) > *bound {
				t.Errorf("%s stops at %v, under the %d containers the %s plan allows", field, *bound, allowed, plan.Name)
			}
		}
	}
}

func (e *env) dial(t *testing.T) *net.TCPConn {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(e.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(testkit.WaitLimit)); err != nil {
		t.Fatal(err)
	}
	return conn.(*net.TCPConn)
}

func TestARequestIsRefusedBeforeABodyItsCallerMayNotSend(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	upload := "PUT /v1/workspaces/acme/containers/" + uuid.NewString() + "/files/content?path=/data/model.bin HTTP/1.1\r\nContent-Type: application/octet-stream\r\n"
	signIn := "POST /v1/device-codes HTTP/1.1\r\nContent-Type: application/json\r\n"
	for _, c := range []struct {
		name, head string
		sent       int
		want       int
	}{
		{"no credential", upload, 1 << 10, http.StatusUnauthorized},
		{"no credential, waiting to be told to continue", upload + "Expect: 100-continue\r\n", 0, http.StatusUnauthorized},
		{"an unknown token", upload + "Authorization: Bearer lc_unknown\r\n", 1 << 10, http.StatusUnauthorized},
		{"another account's token", upload + "Authorization: Bearer " + e.outsider + "\r\n", 1 << 10, http.StatusForbidden},
		{"a device sign-in, which anyone may start", signIn, 1<<20 + 64<<10, http.StatusRequestEntityTooLarge},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			conn := e.dial(t)
			if _, err := fmt.Fprintf(conn, "%sHost: api.test\r\nContent-Length: %d\r\n\r\n%s", c.head, 4<<20, strings.Repeat("x", c.sent)); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("no answer before the rest of the body: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != c.want {
				t.Fatalf("answered %d before the rest of the body; want %d", resp.StatusCode, c.want)
			}
		})
	}
}

func TestATokenRestrictedToOneWorkspaceIsRefusedEveryAccountOperationBeforeItsBody(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.token("admin@example.com", true)
	restricted, err := e.identity.CreateToken(t.Context(), "admin@example.com", "acme", "ci")
	if err != nil {
		t.Fatal(err)
	}
	someone, code := uuid.NewString(), "ABCD-EFGH"
	for _, op := range []string{
		"GET /v1/me/sign-in-providers",
		"GET /v1/tokens", "POST /v1/tokens", "DELETE /v1/tokens/" + someone,
		"GET /v1/device-codes/" + code, "POST /v1/device-codes/" + code + "/approve", "POST /v1/device-codes/" + code + "/deny",
		"POST /v1/workspaces", "DELETE /v1/workspaces/acme",
		"POST /v1/invitations/" + someone + "/accept",
		"PATCH /v1/users/" + someone,
		"GET /v1/feedback", "POST /v1/feedback", "DELETE /v1/feedback/" + someone,
		"GET /v1/domains", "POST /v1/domains", "GET /v1/domains/api.example.com", "DELETE /v1/domains/api.example.com",
		"GET /v1/billing", "PUT /v1/billing/preferences", "POST /v1/billing/automatic-reload/resume", "PUT /v1/billing/plan",
		"POST /v1/billing/payment-method-sessions", "POST /v1/billing/portal-sessions", "POST /v1/billing/credit-purchases",
		"GET /v1/billing/costs", "GET /v1/billing/cost-series", "GET /v1/billing/accounts", "PUT /v1/billing/accounts/" + someone + "/complimentary",
		"GET /v1/compute/instances",
		"GET /v1/aws-connection", "POST /v1/aws-connection", "DELETE /v1/aws-connection", "POST /v1/aws-connection/validate",
		"POST /v1/aws-connection/reconnect", "DELETE /v1/aws-connection/reconnect", "POST /v1/aws-connection/retry", "POST /v1/aws-connection/forget",
		"GET /v1/fleet", "GET /v1/fleet/nodes", "GET /v1/fleet/spend",
		"GET /v1/admin-alerts", "PUT /v1/admin-alerts", "GET /v1/admin-metrics",
		"GET /v1/machines", "POST /v1/machines/join-command", "PATCH /v1/machines/gpu-1", "DELETE /v1/machines/gpu-1",
	} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			conn := e.dial(t)
			if _, err := fmt.Fprintf(conn, "%s HTTP/1.1\r\nHost: api.test\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n{",
				op, restricted, 4<<20); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("no answer before the rest of the body: %v", err)
			}
			var answer apitypes.Error
			err = json.NewDecoder(resp.Body).Decode(&answer)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusForbidden || answer.Code != apitypes.Forbidden {
				t.Fatalf("answered %d %+v (%v) before the rest of the body; want 403 forbidden", resp.StatusCode, answer, err)
			}
		})
	}
}

func TestABodyItsCallerBreaksIsABadRequest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	upload := "PUT /v1/workspaces/acme/containers/" + uuid.NewString() + "/files/content?path=/data/model.bin HTTP/1.1\r\n" +
		"Host: api.test\r\nAuthorization: Bearer " + e.owner + "\r\nContent-Type: application/octet-stream\r\n"
	for _, c := range []struct {
		name, request string
		closes        bool
	}{
		{"shorter than it said, then ended", upload + "Content-Length: 4096\r\n\r\n" + strings.Repeat("x", 1024), true},
		{"broken chunk framing", upload + "Transfer-Encoding: chunked\r\n\r\nzz\r\n", false},
		{"a Resend delivery shorter than it said, then ended",
			"POST /webhooks/resend HTTP/1.1\r\nHost: api.test\r\nContent-Length: 4096\r\n\r\n" + strings.Repeat("x", 1024), true},
		{"a Stripe delivery with broken chunk framing", "POST /webhooks/stripe HTTP/1.1\r\nHost: api.test\r\nTransfer-Encoding: chunked\r\n\r\nzz\r\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			conn := e.dial(t)
			if _, err := io.WriteString(conn, c.request); err != nil {
				t.Fatal(err)
			}
			if c.closes {
				if err := conn.CloseWrite(); err != nil {
					t.Fatal(err)
				}
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			var answer apitypes.Error
			err = json.NewDecoder(resp.Body).Decode(&answer)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusBadRequest || answer.Code != apitypes.InvalidRequest {
				t.Fatalf("answered %d %+v (%v); want 400 invalid_request", resp.StatusCode, answer, err)
			}
		})
	}
}

func TestWorkspaceOperationsAuthorizeEveryCaller(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e := newEnv(t)
	e.deploy()
	admin := e.token("admin@example.com", true)
	if _, err := e.identity.CreateWorkspace(ctx, "other", "owner@example.com"); err != nil {
		t.Fatal(err)
	}
	scoped, err := e.identity.CreateToken(ctx, "owner@example.com", "acme", "ci")
	if err != nil {
		t.Fatal(err)
	}
	unknown := uuid.NewString()
	workload := "/apps/reports/workloads/function/summarize_sales"
	ops := []struct {
		method, path string
		body         any
	}{
		{"GET", "", nil},
		{"GET", "/secrets", nil},
		{"GET", "/sandboxes", nil},
		{"GET", "/invitations", nil},
		{"GET", "/apps", nil},
		{"GET", "/workloads", nil},
		{"GET", workload, nil},
		{"GET", workload + "/performance", nil},
		{"GET", workload + "/metrics", nil},
		{"GET", "/tasks", nil},
		{"GET", "/tasks/" + unknown + "/call-graph", nil},
		{"POST", "/tasks/cancel", apitypes.CancelTasksRequest{TaskIds: []uuid.UUID{uuid.New()}}},
		{"POST", "/tasks/wait", apitypes.WaitTasksRequest{TaskIds: []uuid.UUID{uuid.New()}}},
		{"GET", "/containers", nil},
		{"GET", "/containers/" + unknown + "/files?path=/", nil},
		{"GET", "/containers/" + unknown + "/metrics", nil},
		{"GET", "/metrics/tasks", nil},
		{"GET", "/metrics/activity", nil},
		{"POST", "/queues/jobs/messages", apitypes.PutQueueMessagesRequest{Messages: [][]byte{[]byte("1")}}},
	}
	for _, c := range []struct {
		name, token, workspace string
		refused                bool
	}{
		{"outsider", e.outsider, "acme", true},
		{"scoped token elsewhere", scoped, "other", true},
		{"scoped token", scoped, "acme", false},
		{"member", e.owner, "other", false},
		{"administrator", admin, "acme", false},
	} {
		for _, op := range ops {
			resp, err := e.send(op.method, "/v1/workspaces/"+c.workspace+op.path, c.token, op.body, nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if refused := resp.StatusCode == http.StatusForbidden; refused != c.refused || resp.StatusCode >= 500 {
				t.Errorf("%s %s %s%s: %d", c.name, op.method, c.workspace, op.path, resp.StatusCode)
			}
		}
	}

	var workspace, container uuid.UUID
	if err := e.pool.QueryRow(ctx, `
with host as (insert into hosts (name, token_hash, state, cpu_millis, memory_bytes)
              values ('h', sha256('h'), 'online', 4000, 1 << 32) returning id)
insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
select w.id, r.id, r.workload_id, 'ready', host.id, 1, 1000, 1 << 28 from workspaces w, releases r, host where w.name = 'acme'
returning workspace_id, id`).Scan(&workspace, &container); err != nil {
		t.Fatal(err)
	}
	principal := identity.ContainerPrincipal{
		Container: container, Workspace: identity.Workspace{ID: identity.WorkspaceID(workspace), Name: "acme", State: identity.WorkspaceActive},
	}
	for path, want := range map[string]int{
		"/v1/workspaces/acme/secrets":                                          http.StatusOK,
		"/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales":  http.StatusOK,
		"/v1/workspaces/acme/containers/" + uuid.NewString() + "/files?path=/": http.StatusNotFound,
		"/v1/workspaces/other/secrets":                                         http.StatusForbidden,
		"/v1/workspaces/acme":                                                  http.StatusForbidden,
		"/v1/me":                                                               http.StatusForbidden,
		"/v1/workspaces/other/apps/reports/workloads/function/summarize_sales/logs": http.StatusForbidden,
		"/v1/workspaces/acme/sandboxes":                                             http.StatusForbidden,
		"/v1/workspaces/other/sandboxes":                                            http.StatusForbidden,
		"/v1/workspaces/acme/databases":                                             http.StatusForbidden,
	} {
		req := httptest.NewRequestWithContext(api.WithContainer(ctx, principal), "GET", path, nil)
		rec := httptest.NewRecorder()
		e.containerAPI.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("container GET %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}
}

func (e *env) runOnHost(result string) {
	ctx := e.t.Context()
	var hostID, containerID uuid.UUID
	err := e.pool.QueryRow(ctx, `
with host as (insert into hosts (name, token_hash, state, cpu_millis, memory_bytes)
              values ('h', sha256('h'), 'online', 4000, 1 << 32) returning id),
     ctr as (insert into containers (workspace_id, release_id, workload_id, state, host_id, slots, cpu_millis, memory_bytes)
             select w.id, r.id, (select workload_id from releases where id = r.id), 'ready', host.id, 1, 1000, 1 << 28
             from workspaces w, releases r, host returning id)
select host.id, ctr.id from host, ctr`).Scan(&hostID, &containerID)
	if err != nil {
		e.t.Error(err)
		return
	}
	host, container := compute.HostID(hostID), execution.ContainerID(containerID)
	listener := database.NewListener(e.pool, slog.New(slog.DiscardHandler), database.ChannelClaim)
	claimed, err := e.execution.ClaimTasks(ctx, listener, host, container, 1, 0)
	if err != nil || len(claimed) != 1 {
		e.t.Errorf("claim: %v %v", claimed, err)
		return
	}
	if err := e.execution.AppendLogs(ctx, host, container, []execution.LogLine{{
		Attempt: claimed[0].Attempt, Stream: execution.LogStdout, Data: "summing\n", Time: time.Now(),
	}}); err != nil {
		e.t.Error(err)
		return
	}
	if err := e.execution.CompleteAttempts(ctx, host, []execution.Completion{{Container: container, Outcome: execution.AttemptOutcome{
		Attempt: claimed[0].Attempt, State: execution.AttemptSucceeded,
		Result: []byte(result),
	}}})[0]; err != nil {
		e.t.Error(err)
		return
	}
}

func TestSubmitWaitFollowLogsAndResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	fnPath := "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales"
	// A value beyond float64 precision passes through unchanged.
	raw := json.RawMessage(`{"args": [[1200, 3500, 800], 9007199254740993], "kwargs": {}}`)
	var submitted apitypes.SubmitTasksResponse
	if status := e.do("POST", fnPath+"/tasks", e.owner, apitypes.SubmitTasksRequest{
		Inputs: []apitypes.TaskInput{{Value: raw}},
	}, &submitted); status != 201 || len(submitted.Tasks) != 1 || submitted.Tasks[0].Status != apitypes.TaskStatusQueued {
		t.Fatalf("submit: %d %+v", status, submitted)
	}
	taskPath := "/v1/workspaces/acme/tasks/" + submitted.Tasks[0].Id.String()
	var stored []byte
	if err := e.pool.QueryRow(t.Context(), "select data from task_inputs").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(stored), "9007199254740993") {
		t.Fatalf("stored input %s lost precision", stored)
	}
	var apiErr apitypes.Error
	if status := e.do("GET", taskPath+"/result", e.owner, nil, &apiErr); status != 409 || apiErr.Code != apitypes.TaskNotFinished {
		t.Fatalf("early result: %d %+v", status, apiErr)
	}

	resp, err := e.send("GET", taskPath+"/logs?follow=true", e.owner, nil, nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("logs: %v %v", resp, err)
	}
	defer func() { _ = resp.Body.Close() }()

	waited := make(chan apitypes.Task, 1)
	go func() {
		var task apitypes.Task
		e.do("GET", taskPath+"?wait_seconds=30", e.owner, nil, &task)
		waited <- task
	}()
	go e.runOnHost("5500")

	scanner := bufio.NewScanner(resp.Body)
	var lines []apitypes.LogEntry
	for scanner.Scan() {
		if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
			continue
		}
		var entry apitypes.LogEntry
		if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
			t.Fatalf("log line %q: %v", scanner.Text(), err)
		}
		lines = append(lines, entry)
	}
	if len(lines) != 1 || lines[0].Data != "summing\n" || lines[0].Attempt != 1 {
		t.Fatalf("log lines %+v", lines)
	}
	select {
	case task := <-waited:
		if task.Status != apitypes.TaskStatusSucceeded {
			t.Fatalf("waited task %+v", task)
		}
	case <-time.After(testkit.WaitLimit):
		t.Fatal("wait did not return after completion")
	}
	var result apitypes.Payload
	if status := e.do("GET", taskPath+"/result", e.owner, nil, &result); status != 200 || result.Value == nil || string(result.Value) != "5500" {
		t.Fatalf("result: %d %+v", status, result)
	}
	var inline apitypes.WaitTasksResponse
	if status := e.do("POST", "/v1/workspaces/acme/tasks/wait", e.owner, apitypes.WaitTasksRequest{TaskIds: []uuid.UUID{submitted.Tasks[0].Id}}, &inline); status != 200 ||
		len(inline.Tasks) != 1 || inline.Tasks[0].ResultOmitted || inline.Tasks[0].Result == nil || string(inline.Tasks[0].Result.Value) != "5500" {
		t.Fatalf("wait after the end: %d %+v", status, inline)
	}
}

func TestWaitTasksResponseStaysWithinTheInlineBudget(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	inputs := make([]apitypes.TaskInput, 30)
	raw := json.RawMessage(`{"args": [], "kwargs": {}}`)
	for n := range inputs {
		inputs[n] = apitypes.TaskInput{Value: raw}
	}
	var submitted apitypes.SubmitTasksResponse
	if status := e.do("POST", "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales/tasks", e.owner,
		apitypes.SubmitTasksRequest{Inputs: inputs}, &submitted); status != 201 {
		t.Fatalf("submit: %d", status)
	}
	ids := make([]uuid.UUID, len(submitted.Tasks))
	for n, task := range submitted.Tasks {
		ids[n] = task.Id
	}
	if _, err := e.pool.Exec(t.Context(), `
with done as (update tasks set status = 'succeeded', finished_at = now() where id = any($1) returning id)
insert into task_results (task_id, data)
select id, convert_to('"' || repeat('a', 200000) || '"', 'UTF8')
from done`, ids); err != nil {
		t.Fatal(err)
	}
	var got apitypes.WaitTasksResponse
	if status := e.do("POST", "/v1/workspaces/acme/tasks/wait", e.owner, apitypes.WaitTasksRequest{TaskIds: ids}, &got); status != 200 {
		t.Fatalf("wait: %d", status)
	}
	inline := 0
	for _, task := range got.Tasks {
		if task.Result != nil {
			inline++
		} else if !task.ResultOmitted {
			t.Errorf("task %s has neither its result nor result_omitted", task.Task.Id)
		}
	}
	if len(got.Tasks) != len(ids) || inline == 0 || inline == len(ids) {
		t.Fatalf("%d of %d tasks inline, want some but not all", inline, len(got.Tasks))
	}
}

func (e *env) runEvents(path string, body apitypes.RunTaskRequest) (int, string, func() (apitypes.TaskRunEvent, bool)) {
	e.t.Helper()
	resp, err := e.send("POST", path, e.owner, body, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = resp.Body.Close() })
	scanner := bufio.NewScanner(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), func() (apitypes.TaskRunEvent, bool) {
		for scanner.Scan() {
			if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
				continue
			}
			var event apitypes.TaskRunEvent
			if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
				e.t.Fatalf("event %q: %v", scanner.Text(), err)
			}
			return event, true
		}
		return apitypes.TaskRunEvent{}, false
	}
}

func TestRunTaskStreamsTheTaskItsLogsAndResult(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	fnPath := "/v1/workspaces/acme/apps/reports/workloads/function/summarize_sales"
	raw := json.RawMessage(`{"args": [[1200, 3500, 800]], "kwargs": {}}`)
	input := apitypes.TaskInput{Value: raw}

	status, contentType, next := e.runEvents(fnPath+"/run", apitypes.RunTaskRequest{Input: input})
	if status != 200 || contentType != "application/x-ndjson" {
		t.Fatalf("run: %d %s", status, contentType)
	}
	admitted, ok := next()
	if !ok || admitted.Task == nil || admitted.Task.Status != apitypes.TaskStatusQueued || admitted.Log != nil {
		t.Fatalf("admitted event %+v", admitted)
	}
	go e.runOnHost("5500")
	logged, ok := next()
	if !ok || logged.Log == nil || logged.Log.Data != "summing\n" || logged.Log.TaskId != admitted.Task.Id {
		t.Fatalf("log event %+v", logged)
	}
	final, ok := next()
	if !ok || final.Task == nil || final.Task.Status != apitypes.TaskStatusSucceeded ||
		final.Result == nil || final.Result.Value == nil || string(final.Result.Value) != "5500" {
		t.Fatalf("final event %+v", final)
	}
	if extra, ok := next(); ok {
		t.Fatalf("event after the final one: %+v", extra)
	}

	_, _, next = e.runEvents(fnPath+"/run?wait_seconds=1", apitypes.RunTaskRequest{Input: input})
	if first, ok := next(); !ok || first.Task == nil {
		t.Fatalf("admitted event %+v", first)
	}
	last, ok := next()
	if !ok || last.Task == nil || last.Task.Status != apitypes.TaskStatusQueued || last.Result != nil {
		t.Fatalf("event after the wait %+v", last)
	}
	if extra, ok := next(); ok {
		t.Fatalf("event after the wait ended: %+v", extra)
	}

	var apiErr apitypes.Error
	missing := "/v1/workspaces/acme/apps/reports/workloads/function/missing/run"
	if status := e.do("POST", missing, e.owner, apitypes.RunTaskRequest{Input: input}, &apiErr); status != 404 || apiErr.Code != apitypes.NotFound {
		t.Fatalf("missing function: %d %+v", status, apiErr)
	}
	if status := e.do("POST", fnPath+"/run", e.outsider, apitypes.RunTaskRequest{Input: input}, &apiErr); status != 403 || apiErr.Code != apitypes.Forbidden {
		t.Fatalf("outsider: %d %+v", status, apiErr)
	}
}

func TestEveryReadOfAnEmptyWorkspaceAnswersWithinTheContract(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	admin := e.token("admin@example.com", true)
	for path, item := range document.Paths.Map() {
		if item.Get == nil || strings.Count(path, "{") != strings.Count(path, "{workspace}") {
			continue
		}
		answer := item.Get.Responses.Status(http.StatusOK)
		if answer == nil || answer.Value.Content.Get("application/json") == nil {
			continue
		}
		for _, token := range []string{e.owner, admin} {
			if status := e.do("GET", strings.ReplaceAll(path, "{workspace}", "acme"), token, nil, nil); status >= 500 {
				t.Errorf("GET %s: %d", path, status)
			}
		}
	}
}

func TestEveryRouteIsMeasuredByItsOperationWithoutItsPath(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	tel, err := telemetry.New(t.Context(), telemetry.Config{Service: "server"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(tel.HTTPHandler(e.handler, slog.New(slog.DiscardHandler)))
	defer server.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	routes := []struct{ method, path, operation string }{
		{"GET", "/v1/me", "GetMe"},
		{"GET", "/v1/workspaces/acme/apps/reports/workloads/endpoint/summarize/invoke", "InvokeEndpoint"},
		{"POST", "/v1/workspaces/acme/apps/reports/workloads/web/web/invoke/orders/42", "InvokeWeb"},
		{"GET", "/install/agent", "GetAgentInstallScript"},
		{"GET", "/v1/links/" + uuid.NewString(), "OpenLink"},
		{"POST", "/webhooks/stripe", "ReceiveStripeWebhook"},
		{"GET", "/auth/start", "StartSignIn"},
	}
	want := map[string]bool{}
	for _, route := range routes {
		req, err := http.NewRequestWithContext(t.Context(), route.method, server.URL+route.path, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+e.owner)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		want[route.operation] = true
	}
	var measured map[string]bool
	testkit.Eventually(t, "every request is measured", func() bool {
		measured = map[string]bool{}
		requests := uint64(0)
		families, err := tel.Registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != "lazycloud_http_request_duration_seconds" {
				continue
			}
			for _, metric := range family.GetMetric() {
				requests += metric.GetHistogram().GetSampleCount()
				for _, label := range metric.GetLabel() {
					if label.GetName() == "operation" {
						measured[label.GetValue()] = true
					}
				}
			}
		}
		return requests == uint64(len(routes))
	})
	if !maps.Equal(measured, want) {
		t.Fatalf("requests are measured as %v, want %v", slices.Sorted(maps.Keys(measured)), slices.Sorted(maps.Keys(want)))
	}
}

func TestRequestLogsAreKnownByTheRecordOrTheLines(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.deploy()
	served := dbtest.One[uuid.UUID](t, e.pool, `
insert into http_requests (id, workspace_id, workload_id, release_id, method, path, status, started_at, duration_ms, request_bytes, response_bytes)
select uuidv7(), a.workspace_id, w.id, w.active_release_id, 'GET', '/', 200, now(), 1, 0, 0
from workloads w join apps a on a.id = w.app_id
limit 1
returning id`)
	var logs apitypes.ContainerLogList
	if status := e.do("GET", "/v1/workspaces/acme/requests/"+served.String()+"/logs", e.owner, nil, &logs); status != 200 || len(logs.Logs) != 0 {
		t.Fatalf("logs of a request that wrote nothing: %d %+v; want 200 and no lines", status, logs)
	}
	open := uuid.New()
	dbtest.Exec(t, e.pool, `
with c as (insert into containers (workspace_id, release_id, workload_id, state, slots, cpu_millis, memory_bytes)
           select a.workspace_id, w.active_release_id, w.id, 'stopped', 1, 1000, 1 << 28
           from workloads w join apps a on a.id = w.app_id limit 1
           returning id, workspace_id)
insert into container_logs (container_id, workspace_id, stream, data, logged_at, request_id)
select id, workspace_id, 'stdout', 'streaming', now(), $1 from c`, open)
	if status := e.do("GET", "/v1/workspaces/acme/requests/"+open.String()+"/logs", e.owner, nil, &logs); status != 200 || len(logs.Logs) != 1 || logs.Logs[0].Data != "streaming" {
		t.Fatalf("logs of a request still being served: %d %+v; want 200 and the line it wrote", status, logs)
	}
	after := "/v1/workspaces/acme/requests/" + open.String() + "/logs?after=" + strconv.FormatInt(logs.Logs[0].Id, 10)
	if status := e.do("GET", after, e.owner, nil, &logs); status != 200 || len(logs.Logs) != 0 {
		t.Fatalf("logs after the last line of a request still being served: %d %+v; want 200 and no lines", status, logs)
	}
	for _, read := range []string{"", "/logs"} {
		var apiErr apitypes.Error
		path := "/v1/workspaces/acme/requests/" + uuid.NewString() + read
		if status := e.do("GET", path, e.owner, nil, &apiErr); status != 404 || apiErr.Code != apitypes.NotFound {
			t.Fatalf("GET %s of a request the workspace did not serve: %d %+v; want 404", path, status, apiErr)
		}
	}
}

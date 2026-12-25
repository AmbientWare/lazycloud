package conformance_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	memregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/conformance"
	"github.com/AmbientWare/lazycloud/internal/api"
	"github.com/AmbientWare/lazycloud/internal/callbacks"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/edge"
	"github.com/AmbientWare/lazycloud/internal/execution"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/schedules"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
)

const user = "dev@lazycloud.test"

// server is the platform's API with no hosts.
type server struct {
	conformance.Client

	workspace identity.WorkspaceID
	storage   *storage.Storage
}

func startServer(t *testing.T) *server {
	t.Helper()
	ctx := t.Context()
	pool := dbtest.New(t)
	logger := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	ident := identity.NewIdentity(pool, identity.Config{PublicURL: "http://127.0.0.1"})
	if _, err := ident.CreateUser(ctx, user, false); err != nil {
		t.Fatal(err)
	}
	workspace, err := ident.CreateWorkspace(ctx, "ws", user)
	if err != nil {
		t.Fatal(err)
	}
	token, err := ident.CreateToken(ctx, user, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	running := execution.NewExecution(pool)
	fleet := compute.NewCompute(pool, running, compute.Config{})
	served := httptest.NewUnstartedServer(nil)
	endpoint := "http://" + served.Listener.Addr().String()
	objects := storagetest.Config(t)
	objects.Links = storage.Links{URL: endpoint + api.LinksPath, Key: []byte("conformance")}
	store := storage.NewStorage(pool, objects, fleet)
	vault := secretstest.New(t, pool)
	for _, name := range []string{"CONFORMANCE_SECRET", "BUCKET_KEY", "BUCKET_SECRET"} {
		if _, err := vault.Set(ctx, workspace.ID, name, "a secret value"); err != nil {
			t.Fatal(err)
		}
	}
	listener := listen(t, pool, logger)
	registry := serveImages(t, pool)
	built, err := images.NewImages(pool, running, vault, store, images.Config{
		Registry: registry, Repository: "lazycloud", Insecure: true, ManagedBase: registry + "/python:{version}",
		PlatformTransferBackoff: images.PlatformTransferBackoff,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, tickets, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	front, err := edge.NewEdge(pool, ident, running, listener, edge.Config{
		URL: "http://lazycloud.localhost", SessionPool: pool, FailureCheckInterval: edge.FailureCheckInterval,
		RequestFlush: edge.RequestFlush, MissReloadInterval: edge.MissReloadInterval, PodTicketKey: tickets,
	}, logger)
	if err != nil {
		t.Fatal(err)
	}
	document, err := api.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	handler, err := api.NewHandler(document, api.Owners{
		Identity: ident, Control: control.NewControl(pool), Storage: store, Execution: running, Images: built, Compute: fleet,
		Secrets: vault, Webhooks: callbacks.NewWebhooks(pool), Schedules: schedules.NewSchedules(pool, running),
		Listener: listener, Edge: front, SSH: execution.NewSSHKeys(pool, vault),
	}, api.Config{PublicURL: "http://127.0.0.1"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	served.Config.Handler = handler
	served.Start()
	t.Cleanup(served.Close)
	return &server{
		Client:    conformance.Client{Endpoint: endpoint, Token: token, Home: t.TempDir()},
		workspace: workspace.ID, storage: store,
	}
}

// serveImages stands in for the hosts that build images: a registry with the
// base the apps name, where every image is ready once it is resolved.
func serveImages(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	served := httptest.NewServer(memregistry.New(memregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(served.Close)
	registry := strings.TrimPrefix(served.URL, "http://")
	base, err := name.ParseReference(registry+"/python:3.12", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(base, empty.Image, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	reference := registry + "/built@sha256:" + strings.Repeat("0", 64)
	dbtest.Exec(t, pool, `
with layer as (
    insert into image_layers (id, blob_digest, diff_id, frames)
    values (gen_random_uuid(), 'sha256:' || repeat('0', 64), 'sha256:' || repeat('0', 64), 0) returning id
)
insert into image_reference_layers (reference, position, layer_id) select $1, 0, id from layer`, reference)
	dbtest.Exec(t, pool, `
create function build_at_once() returns trigger language plpgsql as $$
begin
    new.reference := tg_argv[0];
    new.ready_at := now();
    return new;
end $$`)
	dbtest.Exec(t, pool, `create trigger build_at_once before insert on images for each row execute function build_at_once('`+reference+`')`)
	return registry
}

func listen(t *testing.T, pool *pgxpool.Pool, logger *slog.Logger) *database.Listener {
	t.Helper()
	listener := database.NewListener(pool, logger, api.Channels()...)
	ctx, stop := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Go(func() { _ = listener.Run(ctx) })
	t.Cleanup(func() { stop(); running.Wait() })
	return listener
}

// unpack downloads a stored source archive into directory, as a host does.
func (s *server) unpack(ctx context.Context, sha256, directory string) error {
	digest, err := storage.ParseDigest(sha256)
	if err != nil {
		return err
	}
	url, err := s.storage.SourceURL(ctx, s.workspace, digest)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return fmt.Errorf("read the source (%s): %w", resp.Status, err)
	}
	for _, member := range archive.File {
		if member.Mode().IsDir() {
			continue
		}
		if err := unpackFile(member, filepath.Join(directory, filepath.FromSlash(member.Name))); err != nil {
			return err
		}
	}
	return nil
}

func unpackFile(member *zip.File, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	content, err := member.Open()
	if err != nil {
		return err
	}
	defer func() { _ = content.Close() }()
	data, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, member.Mode().Perm())
}

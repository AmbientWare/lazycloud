package main

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/secrets/secretstest"
	"github.com/AmbientWare/lazycloud/internal/storage/storagetest"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// drainWatch reports the server's drain beginning and holds it there until
// over is done.
type drainWatch struct {
	slog.Handler
	begun chan struct{}
	over  context.Context
}

func (drainWatch) Enabled(context.Context, slog.Level) bool { return true }

func (w drainWatch) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "draining" {
		close(w.begun)
		<-w.over.Done()
	}
	return nil
}

// After shutdown starts the server reports draining on /readyz while the
// API still answers, so a load balancer stops routing to it before its
// listeners close.
// Background work outlives the drain: a token used while draining is still
// recorded.
func TestServeDrainsOnShutdown(t *testing.T) {
	pool := dbtest.New(t)
	key := secretstest.KeyFile(t)
	ident := identity.NewIdentity(pool, identity.Config{})
	if _, err := ident.CreateUser(t.Context(), "drain@example.com", false); err != nil {
		t.Fatal(err)
	}
	token, err := ident.CreateToken(t.Context(), "drain@example.com", "", "drain")
	if err != nil {
		t.Fatal(err)
	}
	cfg := serveConfig{objectStore: storagetest.Config(t), secretsKey: key, drainDelay: time.Millisecond}
	cfg.images.Registry = "127.0.0.1:1"
	ls := listeners{http: testkit.Listen(t), grpc: testkit.Listen(t), health: testkit.Listen(t), edge: testkit.Listen(t), relay: testkit.Listen(t), tcp: testkit.Listen(t)}
	cfg.tcp.url = "tls://tcp.lazycloud.localhost"
	cfg.tcp.cert, cfg.tcp.key = certificateFiles(t)
	cfg.edgeURL, cfg.relayURL = "http://lazycloud.localhost:8082", ls.relay.Addr().String()
	api := "http://" + ls.http.Addr().String()
	probes := "http://" + ls.health.Addr().String()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tel, err := telemetry.New(t.Context(), telemetry.Config{Service: "server"})
	if err != nil {
		t.Fatal(err)
	}
	over, endDrain := context.WithCancel(context.Background())
	defer endDrain()
	drain := drainWatch{Handler: slog.DiscardHandler, begun: make(chan struct{}), over: over}
	done := make(chan error, 1)
	go func() {
		done <- serveWith(ctx, pool, pool, cfg, tel, slog.New(drain), ls)
	}()

	waitReady(t, probes+"/readyz", done)
	if status := get(t, probes+"/healthz", ""); status != http.StatusOK {
		t.Fatalf("healthz = %d, want 200", status)
	}
	if status := get(t, api+"/readyz", ""); status == http.StatusOK {
		t.Fatal("the API port answers /readyz; probes belong on the health port")
	}

	cancel()
	select {
	case <-drain.begun:
	case err := <-done:
		t.Fatalf("the server stopped without draining: %v", err)
	}
	if status := get(t, probes+"/readyz", ""); status != http.StatusServiceUnavailable {
		t.Fatalf("readyz while draining = %d, want 503", status)
	}
	if status := get(t, api+"/v1/me", token); status != http.StatusOK {
		t.Fatalf("API while draining = %d, want 200", status)
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", ls.tcp.Addr().String())
	if err != nil {
		t.Fatalf("a TCP connection while draining: %v", err)
	}
	_ = conn.Close()
	endDrain()
	if err := <-done; err != nil {
		t.Fatalf("serve: %v", err)
	}
	for _, l := range []net.Listener{ls.http, ls.health, ls.tcp} {
		if conn, err := dialer.DialContext(t.Context(), "tcp", l.Addr().String()); err == nil {
			_ = conn.Close()
			t.Fatalf("%s still accepts after shutdown", l.Addr())
		}
	}
	var used *time.Time
	if err := pool.QueryRow(t.Context(), "select last_used_at from api_tokens where name = 'drain'").Scan(&used); err != nil || used == nil {
		t.Fatalf("token use during the drain was not recorded: %v %v", used, err)
	}
}

func certificateFiles(t *testing.T) (cert, key string) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	pair := server.TLS.Certificates[0]
	private, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	for path, block := range map[string]*pem.Block{cert: {Type: "CERTIFICATE", Bytes: pair.Certificate[0]}, key: {Type: "PRIVATE KEY", Bytes: private}} {
		if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return cert, key
}

func get(t *testing.T, url, token string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func waitReady(t *testing.T, url string, serving <-chan error) {
	t.Helper()
	testkit.Eventually(t, "GET "+url+" returns 200", func() bool {
		select {
		case err := <-serving:
			t.Fatalf("serving ended before GET %s returned 200: %v", url, err)
		default:
		}
		// A listener nothing serves yet accepts and never answers.
		poll, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(poll, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
}

// Flag help prints each flag's default, and the database flags default to
// URLs that carry the password.
func TestHelpOmitsDatabaseCredentials(t *testing.T) {
	t.Setenv("LAZYCLOUD_DATABASE_URL", "postgres://user:database-password@db/lazycloud")
	t.Setenv("LAZYCLOUD_DATABASE_SESSION_URL", "postgres://user:session-password@db/lazycloud")
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	var help strings.Builder
	fs.SetOutput(&help)
	dbURL, sessionURL := databaseFlag(fs), sessionFlag(fs)
	if err := fs.Parse([]string{"-help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parse -help = %v, want flag.ErrHelp", err)
	}
	if strings.Contains(help.String(), "password") {
		t.Fatalf("help printed a credential:\n%s", help.String())
	}
	if *dbURL != os.Getenv("LAZYCLOUD_DATABASE_URL") || *sessionURL != os.Getenv("LAZYCLOUD_DATABASE_SESSION_URL") {
		t.Fatalf("flags = %q, %q; want the environment's URLs", *dbURL, *sessionURL)
	}
}

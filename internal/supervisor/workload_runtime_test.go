package supervisor

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

func (c *linkConn) configureWith(t *testing.T, cfg *hostproto.Configure) {
	t.Helper()
	workspace, err := filepath.Abs("testdata/workspace")
	if err != nil {
		t.Fatal(err)
	}
	cfg.RunnerCommand = []string{"python3", "-m", "runner"}
	cfg.WorkingDirectory = workspace
	c.send(t, &hostproto.SupervisorCommand{Body: &hostproto.SupervisorCommand_Configure{Configure: cfg}})
}

func TestSupervisorRedactsSecretsFromOutputAndFailures(t *testing.T) {
	t.Setenv("WR_SECRET", "hunter2-hunter2")
	t.Run("a runner per slot", func(t *testing.T) {
		h := startSupervisor(t)
		c := h.accept()
		c.configureWith(t, &hostproto.Configure{Handler: "app:handle", Slots: 1, SecretEnv: []string{"WR_SECRET"}})
		c.until(t, isReady)

		c.run(t, "leak", `{"args": ["echo", "hunter2-hunter2"]}`)
		m, output := c.until(t, finished("leak"))
		if strings.Contains(output["leak"], "hunter2") || !strings.Contains(output["leak"], "********") {
			t.Fatalf("output %q", output["leak"])
		}
		e := m.GetFinished().GetFailure().GetError()
		if e.GetMessage() != "failed with ********" || strings.Contains(e.GetTraceback(), "hunter2") {
			t.Fatalf("failure %v", e)
		}
		if exc := m.GetFinished().GetFailure().GetException(); len(exc) != 0 {
			t.Fatalf("an exception pickle holding the secret was kept: %q", exc)
		}
		c.run(t, "plain", `{"args": ["echo", "harmless"]}`)
		m, _ = c.until(t, finished("plain"))
		if len(m.GetFinished().GetFailure().GetException()) == 0 {
			t.Fatal("an exception without secrets lost its pickle")
		}

		// The first write reaches the agent only after the supervisor read
		// it, so the write the gate holds back arrives in a later read.
		gate := filepath.Join(t.TempDir(), "release")
		c.run(t, "halves", `{"args": ["halves", "hunter2-hunter2", "`+gate+`"]}`)
		_, output = c.until(t, said("halves", "token"))
		first := output["halves"]
		release(t, gate)
		_, output = c.until(t, finished("halves"))
		if first != "token " || output["halves"] != "******** end" {
			t.Fatalf("a secret split across two reads came out as %q then %q", first, output["halves"])
		}
	})

	t.Run("slots sharing one runner", func(t *testing.T) {
		h := startSupervisor(t)
		c := h.accept()
		c.configureWith(t, &hostproto.Configure{Handler: "app:handle", Slots: 2, InProcess: true, SecretEnv: []string{"WR_SECRET"}})
		c.until(t, isReady)

		c.run(t, "split", `{"args": ["split", "hunter2-hunter2"]}`)
		_, output := c.until(t, finished("split"))
		if output["split"] != "********" {
			t.Fatalf("a secret split across two output frames came out as %q", output["split"])
		}
	})
}

type apiLink struct{ linkServer }

func (l *apiLink) API(stream hostproto.ContainerLink_APIServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	body := append([]byte(nil), first.GetBody()...)
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		body = append(body, msg.GetBody()...)
	}
	head := &hostproto.ResponseHead{Status: http.StatusTeapot}
	for _, h := range first.GetHead().GetHeaders() {
		head.Headers = append(head.Headers, &hostproto.Header{Name: "Echo-" + h.GetName(), Value: h.GetValue()})
	}
	if err := stream.Send(&hostproto.APIResponse{Head: head, Body: []byte(first.GetHead().GetMethod() + " " + first.GetHead().GetTarget() + "\n")}); err != nil {
		return err
	}
	return stream.Send(&hostproto.APIResponse{Body: body})
}

func TestContainerAPISocketRelaysRequestsToTheAgent(t *testing.T) {
	dir := testkit.ShortDir(t)
	socket := filepath.Join(dir, "api.sock")
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, "agent.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	hostproto.RegisterContainerLinkServer(server, &apiLink{})
	go func() { _ = server.Serve(lis) }()
	defer server.Stop()
	conn, err := grpc.NewClient("unix:"+filepath.Join(dir, "agent.sock"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- (&Supervisor{}).serveAPI(ctx, socket, hostproto.NewContainerLinkClient(conn)) }()
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	waitForSocket(t, socket)

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://container/v1/x?y=1", strings.NewReader("payload"))
	req.Header.Set("Authorization", "Bearer lc_should_not_pass")
	req.Header.Set("LazyCloud-Task", "t-1")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot || string(body) != "POST /v1/x?y=1\npayload" ||
		resp.Header.Get("Echo-Lazycloud-Task") != "t-1" || resp.Header.Get("Echo-Authorization") != "" {
		t.Fatalf("relayed %d %q %v", resp.StatusCode, body, resp.Header)
	}

	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
}

// waitForSocket waits until the socket at path accepts connections; its
// file exists from bind, before the server listens.
func waitForSocket(t *testing.T, path string) {
	t.Helper()
	testkit.Eventually(t, "the API socket accepts a connection", func() bool {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
}

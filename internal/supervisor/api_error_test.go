package supervisor

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// containerAPI serves the container API socket against link, as the agent's
// side of the container link, and returns a client of that socket.
func containerAPI(t *testing.T, link hostproto.ContainerLinkServer) *http.Client {
	t.Helper()
	dir := testkit.ShortDir(t)
	socket, agent := filepath.Join(dir, "api.sock"), filepath.Join(dir, "agent.sock")
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", agent)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	hostproto.RegisterContainerLinkServer(server, link)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("unix:"+agent, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- (&Supervisor{}).serveAPI(ctx, socket, hostproto.NewContainerLinkClient(conn)) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	waitForSocket(t, socket)
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
}

type refusingLink struct {
	linkServer
	code codes.Code
}

func (l *refusingLink) API(hostproto.ContainerLink_APIServer) error {
	return status.Error(l.code, "refused")
}

func TestAContainerAPIRefusalAnswersAStatusThatAgreesWithItsCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		code   codes.Code
		status int
		want   apitypes.ErrorCode
	}{
		{"the link is down", codes.Unavailable, http.StatusServiceUnavailable, apitypes.Unavailable},
		{"the host failed the call", codes.Internal, http.StatusServiceUnavailable, apitypes.Unavailable},
		{"too many calls are in flight", codes.ResourceExhausted, http.StatusTooManyRequests, apitypes.RateLimited},
		{"the call is not allowed", codes.PermissionDenied, http.StatusForbidden, apitypes.Forbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := containerAPI(t, &refusingLink{code: tc.code})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://container/v1/x", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			var body apitypes.Error
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("answered %d with a body that is not an Error: %v", resp.StatusCode, err)
			}
			if resp.StatusCode != tc.status || body.Code != tc.want || body.Code.HTTPStatus() != resp.StatusCode {
				t.Fatalf("answered %d %q; want %d %q", resp.StatusCode, body.Code, tc.status, tc.want)
			}
		})
	}
}

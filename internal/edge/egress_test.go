package edge

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// sendingStream is one host stream whose container answers 200 with a body
// of size bytes.
type sendingStream struct {
	grpc.ServerStream
	ctx      context.Context
	size     int
	answered int
}

func (s *sendingStream) Context() context.Context { return s.ctx }

func (s *sendingStream) Send(*hostproto.ForwardDown) error { return nil }

func (s *sendingStream) Recv() (*hostproto.ForwardUp, error) {
	s.answered++
	switch s.answered {
	case 1:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Head{Head: &hostproto.ResponseHead{Status: http.StatusOK}}}, nil
	case 2:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_Data{Data: make([]byte, s.size)}}, nil
	case 3:
		return &hostproto.ForwardUp{Body: &hostproto.ForwardUp_End{End: &hostproto.End{}}}, nil
	}
	return nil, io.EOF
}

// portContainer inserts a workload of kind that exposes podFixturePort, with
// one ready container on host, and returns both.
func portContainer(t *testing.T, pool *pgxpool.Pool, host uuid.UUID, kind string) (workload, container uuid.UUID) {
	t.Helper()
	workload, _ = podFixture(t, pool, host, kind, 1)
	dbtest.Exec(t, pool, "update workloads set kind = $2 where id = $1", workload, kind)
	return workload, readyPodContainer(t, pool, workload, host)
}

// billedTo returns the egress recorded, by the workload it is billed to.
func billedTo(t *testing.T, pool *pgxpool.Pool) map[egressKey]int64 {
	t.Helper()
	rows, err := pool.Query(t.Context(), `select workspace_id, app_id, workload_id, sum(bytes)::bigint from egress_quarters group by 1, 2, 3`)
	if err != nil {
		t.Fatal(err)
	}
	billed := map[egressKey]int64{}
	var key egressKey
	var sent int64
	if _, err := pgx.ForEachRow(rows, []any{&key.workspace, &key.app, &key.workload, &sent}, func() error {
		billed[key] = sent
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return billed
}

// awaitBilled waits until size bytes are billed and fails unless they are
// all billed to workload.
func awaitBilled(t *testing.T, pool *pgxpool.Pool, workload uuid.UUID, size int64) {
	t.Helper()
	want := egressKey{workload: workload}
	if err := pool.QueryRow(t.Context(), `
select a.workspace_id, a.id from workloads w join apps a on a.id = w.app_id where w.id = $1`, workload).Scan(&want.workspace, &want.app); err != nil {
		t.Fatal(err)
	}
	got := testkit.Await(t, "what the workload sent is billed", func() (map[egressKey]int64, bool) {
		billed := billedTo(t, pool)
		return billed, billed[want] >= size
	})
	if !maps.Equal(got, map[egressKey]int64{want: size}) {
		t.Fatalf("after the workload sent its caller %d bytes, egress is %v; want those bytes billed to its workspace, app and workload %v", size, got, want)
	}
}

// A pod's or sandbox's port answers through the edge as an endpoint does, so
// what it sends is its workload's egress the same way.
func TestWhatAPodOrSandboxPortSendsItsCallerIsBilledAsItsEgress(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pod", "sandbox"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			host := dbtest.NewHost(t, pool, 4000, 1<<32)
			workload, container := portContainer(t, pool, host, kind)
			e := newTestEdge(t, pool)
			writingRequests(t, e)
			const size = 1 << 20
			parkStreams(t, e, host, func(ctx context.Context) hostproto.HostData_ForwardServer {
				return &sendingStream{ctx: ctx, size: size}
			})

			w := httptest.NewRecorder()
			e.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, e.ContainerPortURL(container, podFixturePort), nil))
			if w.Code != http.StatusOK || w.Body.Len() != size {
				t.Fatalf("the %s's port answered %d with %d bytes; want 200 with %d", kind, w.Code, w.Body.Len(), size)
			}
			awaitBilled(t, pool, workload, size)
		})
	}
}

func TestWhatAPodPortSendsOnAnUpgradedConnectionIsBilledAsItsEgress(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	host := dbtest.NewHost(t, pool, 4000, 1<<32)
	workload, container := portContainer(t, pool, host, "pod")
	e := newTestEdge(t, pool)
	writingRequests(t, e)
	receive := upgradedConnection(t, e, host, strings.TrimPrefix(e.ContainerPortURL(container, podFixturePort), "http://"))

	const frame = 1 << 20
	receive(frame)
	awaitBilled(t, pool, workload, frame)
}

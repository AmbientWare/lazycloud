//go:build hostruntime

package acceptance

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/control"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const capacityApp = `
import lazycloud

app = lazycloud.App("load")


@app.endpoint(name="sleepy")
def sleepy(version: str = "v1"):
    return {"version": version}
`

func capacitySpec(source string, workers, concurrency, maxContainers, maxPending int) apitypes.WorkloadSpec {
	route := "/"
	s := spec("sleepy", "app:sleepy", source, &apitypes.HttpSpec{Kind: apitypes.HttpKindEndpoint, Route: &route, Workers: &workers})
	keepWarm, timeout, tpc := 30, 120, workers*concurrency
	s.Concurrency, s.KeepWarmSeconds, s.TimeoutSeconds, s.MaxPendingTasks = &concurrency, &keepWarm, &timeout, &maxPending
	s.Autoscaler = &apitypes.Autoscaler{MaxContainers: &maxContainers, TasksPerContainer: &tpc}
	return s
}

const holdApp = `
async def app(scope, receive, send):
    if scope["type"] != "http":
        return
    await send({"type": "http.response.start", "status": 200, "headers": [(b"content-type", b"text/plain")]})
    if scope["path"] == "/hold":
        await send({"type": "http.response.body", "body": b"held\n", "more_body": True})
    while (await receive()).get("more_body"):
        pass
    await send({"type": "http.response.body", "body": b"done\n"})
`

func holdSpec(source, name string, concurrency, maxContainers, maxPending int) apitypes.WorkloadSpec {
	s := asgiSpec(source, name, "app:app", apitypes.HttpKindAsgi, concurrency)
	timeout := 2 * int(testkit.WaitLimit.Seconds())
	s.TimeoutSeconds, s.MaxPendingTasks = &timeout, &maxPending
	s.Autoscaler = &apitypes.Autoscaler{MaxContainers: &maxContainers, TasksPerContainer: &concurrency}
	// Three containers of the test's workloads fit a one-core host.
	s.Resources.CpuMillis = 125
	return s
}

// heldRequest occupies one slot of holdApp from the handler's first line
// until its request body ends, which needs no slot of its own.
type heldRequest struct {
	body   *io.PipeWriter
	answer io.ReadCloser
	rest   *bufio.Reader
}

func (p *platform) hold(ctx context.Context, url string) (*heldRequest, error) {
	reader, writer := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := p.client.Do(req)
	if err != nil {
		_ = writer.Close()
		return nil, err
	}
	rest := bufio.NewReader(resp.Body)
	line, err := rest.ReadString('\n')
	if err == nil && (resp.StatusCode != http.StatusOK || line != "held\n") {
		err = errors.New("its handler does not hold it")
	}
	if err != nil {
		_ = writer.Close()
		_ = resp.Body.Close()
		return nil, fmt.Errorf("a request to hold answered %d %q: %w", resp.StatusCode, line, err)
	}
	return &heldRequest{body: writer, answer: resp.Body, rest: rest}, nil
}

func (h *heldRequest) release() error {
	_ = h.body.Close()
	rest, err := io.ReadAll(h.rest)
	_ = h.answer.Close()
	if err == nil && string(rest) != "done\n" {
		err = errors.New("its handler did not finish")
	}
	if err != nil {
		return fmt.Errorf("a released request ended with %q: %w", rest, err)
	}
	return nil
}

type answered struct {
	status int
	body   string
	err    error
}

func (p *platform) get(ctx context.Context, url string) answered {
	return p.send(ctx, http.MethodGet, url, nil)
}

// streamedBodyBytes is more than an edge keeps of a body, so a request that
// carries it can only be sent to a container once.
const streamedBodyBytes = 256 << 10

// postStreamed sends a body of streamedBodyBytes that the client sends once
// and gives no length for.
func (p *platform) postStreamed(ctx context.Context, url string) answered {
	return p.send(ctx, http.MethodPost, url, io.LimitReader(endless{}, streamedBodyBytes))
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

func (p *platform) send(ctx context.Context, method, url string, sent io.Reader) answered {
	req, err := http.NewRequestWithContext(ctx, method, url, sent)
	if err != nil {
		return answered{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	resp, err := p.client.Do(req)
	if err != nil {
		return answered{err: err}
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return answered{status: resp.StatusCode, body: string(body), err: err}
}

// holdSlots holds every slot of the workload at once, which takes all of its
// containers.
func (p *platform) holdSlots(ctx context.Context, url string, slots int) []*heldRequest {
	t := p.t
	t.Helper()
	held, failed := make([]*heldRequest, slots), make([]error, slots)
	var holding sync.WaitGroup
	for i := range slots {
		holding.Go(func() { held[i], failed[i] = p.hold(ctx, url+"/hold") })
	}
	holding.Wait()
	if err := errors.Join(failed...); err != nil {
		t.Fatalf("hold %d requests at once: %v", slots, err)
	}
	return held
}

// burst holds every slot of the workload, sends maxPending+rejected more
// requests, releases the held ones once the rejections are in, and expects
// every other request served.
func (p *platform) burst(url string, slots, maxPending, rejected int) {
	t := p.t
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var requests sync.WaitGroup
	defer requests.Wait()
	defer cancel()

	held := p.holdSlots(ctx, url, slots)
	answers := make(chan answered, maxPending+rejected)
	for range maxPending + rejected {
		requests.Go(func() { answers <- p.get(ctx, url) })
	}
	expect := func(want int, which string) {
		t.Helper()
		select {
		case a := <-answers:
			if a.err != nil || a.status != want {
				t.Fatalf("a request %s answered %d, %v; want %d", which, a.status, a.err, want)
			}
		case <-time.After(testkit.WaitLimit):
			t.Fatalf("no answer to a request %s", which)
		}
	}
	for range rejected {
		expect(http.StatusTooManyRequests, "past max_pending while every slot is held")
	}
	for _, h := range held {
		if err := h.release(); err != nil {
			t.Fatal(err)
		}
	}
	for range maxPending {
		expect(http.StatusOK, "that waited for a slot")
	}
}

const edgesInTurn = 2

// queueAcrossEdges holds every slot of the workload through one edge, then
// sends maxPending more requests through both in turn, each with a body its
// client sends once. An edge counts only its own requests on a container,
// so the other edge sends its requests to full containers. Their hosts
// refuse them before any of the body is sent: each still waits in the one
// line and counts in the demand the edges publish, both edges turn a
// further request away, and every waiting one is served with its body once
// the held are released.
func (p *platform) queueAcrossEdges(name, url string, slots, maxPending int, both *http.Client) {
	t := p.t
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	var requests sync.WaitGroup
	defer requests.Wait()
	defer cancel()

	held := p.holdSlots(ctx, url, slots)
	one := p.client
	p.client = both
	defer func() { p.client = one }()
	answers := make(chan answered, maxPending)
	for range maxPending {
		requests.Go(func() { answers <- p.postStreamed(ctx, url) })
	}
	testkit.Eventually(t, "the edges publish every held and waiting request as demand", func() bool {
		select {
		case a := <-answers:
			t.Fatalf("a request past capacity answered %d %q, %v while every slot was held; want it to wait", a.status, a.body, a.err)
		default:
		}
		var demand int
		if err := p.pool.QueryRow(ctx, `
select coalesce(sum(l.in_flight + l.waiting), 0)
from endpoint_loads l join releases r on r.id = l.release_id join workloads w on w.id = r.workload_id
where w.name = $1 and l.expires_at > now()`, name).Scan(&demand); err != nil {
			t.Fatal(err)
		}
		return demand == slots+maxPending
	})
	testkit.Eventually(t, "both edges turn a request past max_pending away", func() bool {
		// Two requests in a row reach both edges. One an edge lets wait is
		// withdrawn, so it holds no place in the line for the next try.
		for range edgesInTurn {
			tryCtx, cancel := context.WithTimeout(ctx, time.Second)
			a := p.get(tryCtx, url)
			cancel()
			if a.err != nil {
				return false
			}
			if a.status != http.StatusTooManyRequests {
				t.Fatalf("a request past max_pending answered %d %q; want 429", a.status, a.body)
			}
		}
		return true
	})
	for _, h := range held {
		if err := h.release(); err != nil {
			t.Fatal(err)
		}
	}
	for range maxPending {
		select {
		case a := <-answers:
			if a.err != nil || a.status != http.StatusOK {
				t.Fatalf("a request that waited for a slot answered %d %q, %v; want 200", a.status, a.body, a.err)
			}
		case <-time.After(testkit.WaitLimit):
			t.Fatal("no answer to a request that waited for a slot")
		}
	}
}

// Requests past a workload's capacity wait, up to max_pending, and are all
// served once slots free; those past max_pending get 429. With two
// containers allowed the waiting requests bring up the second, and none is
// lost across them. The same holds when the requests arrive at two servers'
// edges.
func TestEndpointQueuesPastCapacityAndRejectsPastMaxPending(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": holdApp})
	rows := []struct {
		name                                          string
		concurrency, containers, maxPending, rejected int
	}{
		{name: "narrow", concurrency: 1, containers: 1, maxPending: 5, rejected: 6},
		{name: "wide", concurrency: 2, containers: 2, maxPending: 12},
	}
	specs := make([]apitypes.WorkloadSpec, len(rows))
	for i, row := range rows {
		specs[i] = holdSpec(source, row.name, row.concurrency, row.containers, row.maxPending)
	}
	p.deploy("load", specs...)
	for _, row := range rows {
		p.burst(p.describe("load", apitypes.WorkloadKindAsgi, row.name).Url, row.concurrency*row.containers, row.maxPending, row.rejected)
	}

	edges := [edgesInTurn]string{p.edgeAddr, p.startEdge()}
	var dialed atomic.Int64
	both := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, edges[dialed.Add(1)%edgesInTurn])
	}}}
	for _, row := range rows {
		p.queueAcrossEdges(row.name, p.describe("load", apitypes.WorkloadKindAsgi, row.name).Url, row.concurrency*row.containers, row.maxPending, both)
	}
}

func TestRedeployKeepsServingUntilTheNewReleaseIsReadyThenDrains(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": capacityApp})
	first := p.deploy("load", capacitySpec(source, 1, 4, 1, 100))
	w := p.describe("load", apitypes.WorkloadKindEndpoint, "sleepy")
	if status, _, body := p.call(http.MethodGet, w.Url, ""); status != http.StatusOK || !strings.Contains(body, "v1") {
		t.Fatalf("v1: %d %s", status, body)
	}
	edited := p.upload(map[string]string{"app.py": strings.Replace(capacityApp, `version: str = "v1"`, `version: str = "v2"`, 1)})
	p.deploy("load", capacitySpec(edited, 1, 4, 1, 100))

	testkit.Eventually(t, "v2 to answer", func() bool {
		status, _, body := p.call(http.MethodGet, w.Url, "")
		if status != http.StatusOK {
			t.Fatalf("request during the redeploy: %d %s", status, body)
		}
		return strings.Contains(body, "v2")
	})
	testkit.Eventually(t, "the replaced release to stop its container", func() bool { return liveContainers(t, p.pool, first.Releases[0].Id) == 0 })
}

func TestEndpointThatFailsToLoadAnswersWithItsError(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": capacityApp + "\nraise RuntimeError('no database configured')\n"})
	p.deploy("load", capacitySpec(source, 1, 1, 1, 100))
	w := p.describe("load", apitypes.WorkloadKindEndpoint, "sleepy")
	status, _, body := p.call(http.MethodGet, w.Url, "")
	if status != http.StatusInternalServerError || !strings.Contains(body, "no database configured") {
		t.Fatalf("request to a release that cannot load: %d %s", status, body)
	}
}

func TestFunctionsAreInvokedOverHTTP(t *testing.T) {
	t.Parallel()
	p := startPlatform(t)
	source := p.upload(map[string]string{"app.py": `
import lazycloud

app = lazycloud.App("reports")


@app.function()
def total(values: list[int], scale: float = 1.0) -> float:
    return sum(values) * scale
`})
	p.deploy("reports", spec("total", "app:total", source, nil))
	url := fmt.Sprintf("http://%s.lazycloud.localhost:%s/?scale=2", control.Subdomain(uuid.UUID(p.workspace.ID), "reports", "total", apitypes.WorkloadKindFunction), p.port())
	status, header, body := p.call(http.MethodPost, url, `{"values": [1200, 3500, 800]}`)
	var out apitypes.Invocation
	if status != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || out.Task.Status != apitypes.TaskStatusSucceeded || out.Result == nil || string(*out.Result) != "11000.0" {
		t.Fatalf("invoke over HTTP: %d %s", status, body)
	}
	if header.Get("X-Task-Id") != out.Task.Id.String() {
		t.Fatalf("X-Task-Id %q; want the task %s", header.Get("X-Task-Id"), out.Task.Id)
	}
	billed := testkit.Await(t, "the function's answer is billed", func() (int64, bool) {
		var bytes int64
		if err := p.pool.QueryRow(t.Context(), `
select coalesce(sum(q.bytes), 0)::bigint from egress_quarters q join workloads w on w.id = q.workload_id where w.name = 'total'`).Scan(&bytes); err != nil {
			t.Fatal(err)
		}
		return bytes, bytes > 0
	})
	if billed != int64(len(body)) {
		t.Fatalf("an answer of %d bytes at the function's URL added %d bytes of egress to the function; want %d", len(body), billed, len(body))
	}
	if status, _, _ := p.call(http.MethodGet, url, ""); status != http.StatusMethodNotAllowed {
		t.Fatalf("GET of a function: %d", status)
	}
}

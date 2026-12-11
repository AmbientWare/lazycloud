package edge

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

type egressKey struct {
	workspace, app, workload uuid.UUID
}

// Flow counts the bytes one response or connection sends its caller, which
// are its workload's egress. Every path that sends a caller what a workload
// answers opens one, whatever the workload's kind. The bytes are booked
// while it is open, into the quarter they are sent in: a long one outlives
// the quarters metering has already priced.
type Flow struct {
	flows *egressFlows
	key   egressKey
	sent  atomic.Int64
	// booked is how much of sent a drain has returned; flows.mu guards it.
	booked int64
}

// OpenFlow starts the count of what one response or connection sends a
// caller of workload. Close ends it.
func (e *Edge) OpenFlow(workspace identity.WorkspaceID, app, workload uuid.UUID) *Flow {
	return e.flows.open(egressKey{workspace: uuid.UUID(workspace), app: app, workload: workload})
}

// Sent counts n bytes the caller was sent.
func (f *Flow) Sent(n int) { f.sent.Add(int64(n)) }

// Writer returns w counting what it sends, plain or after an upgrade.
func (f *Flow) Writer(w http.ResponseWriter) http.ResponseWriter { return f.meter(w) }

func (f *Flow) Close() { f.flows.close(f) }

func (f *Flow) meter(w http.ResponseWriter) *meteredWriter {
	return &meteredWriter{ResponseWriter: w, flow: f}
}

func (f *Flow) unbookedLocked() int64 {
	sent := f.sent.Load()
	unbooked := sent - f.booked
	f.booked = sent
	return unbooked
}

// meteredWriter counts a response's bytes on its flow and keeps its status.
type meteredWriter struct {
	http.ResponseWriter
	flow   *Flow
	status int
}

func (w *meteredWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *meteredWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.flow.Sent(n)
	return n, err
}

// Hijack takes over the connection of an upgraded exchange. What the
// workload then sends the client counts as the response's bytes.
func (w *meteredWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, fmt.Errorf("take over the connection: %w", err)
	}
	w.status = http.StatusSwitchingProtocols
	return &countedConn{Conn: conn, flow: w.flow}, rw, nil
}

// Unwrap lets http.ResponseController reach the connection.
func (w *meteredWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// countedConn counts the bytes written to the client on flow.
type countedConn struct {
	net.Conn
	flow *Flow
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.flow.Sent(n)
	return n, err //nolint:wrapcheck // io.Copy passes the connection's own error on.
}

type egressFlows struct {
	mu     sync.Mutex
	live   map[*Flow]struct{}
	closed map[egressKey]int64
}

func (f *egressFlows) open(key egressKey) *Flow {
	flow := &Flow{flows: f, key: key}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.live == nil {
		f.live = map[*Flow]struct{}{}
	}
	f.live[flow] = struct{}{}
	return flow
}

func (f *egressFlows) close(flow *Flow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, flow)
	if sent := flow.unbookedLocked(); sent > 0 {
		if f.closed == nil {
			f.closed = map[egressKey]int64{}
		}
		f.closed[flow.key] += sent
	}
}

// drain returns the bytes sent since the last drain, by workload.
func (f *egressFlows) drain() map[egressKey]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.closed
	f.closed = nil
	if out == nil {
		out = map[egressKey]int64{}
	}
	for flow := range f.live {
		if sent := flow.unbookedLocked(); sent > 0 {
			out[flow.key] += sent
		}
	}
	return out
}

type periodKey struct {
	egressKey
	period time.Time
}

// egressOf lists the bytes sent per workload and quarter in one order every
// edge shares, so concurrent writers lock the quarters' rows alike.
func egressOf(totals map[periodKey]int64) []billing.Egress {
	keys := slices.SortedFunc(maps.Keys(totals), func(a, b periodKey) int {
		return cmp.Or(
			bytes.Compare(a.workspace[:], b.workspace[:]), bytes.Compare(a.app[:], b.app[:]),
			bytes.Compare(a.workload[:], b.workload[:]), a.period.Compare(b.period),
		)
	})
	out := make([]billing.Egress, 0, len(keys))
	for _, k := range keys {
		app, workload := k.app, k.workload
		out = append(out, billing.Egress{Workspace: k.workspace, App: &app, Workload: &workload, Bytes: totals[k], At: k.period})
	}
	return out
}

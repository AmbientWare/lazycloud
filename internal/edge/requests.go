package edge

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/batch"
	"github.com/AmbientWare/lazycloud/internal/billing"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const (
	// RequestIDHeader carries a request's id to the workload and back.
	RequestIDHeader     = "X-Request-Id"
	requestQueue        = 8192
	maxPendingCallbacks = 1000
	requestBatch        = 500
	callbackFlush       = 50 * time.Millisecond
	pruneInterval       = 10 * time.Minute
	pruneBatch          = 10_000
	pruneBudget         = time.Minute
	finalFlush          = 5 * time.Second
	maxPathLength       = 1024
	statusClientClosed  = 499
)

type requestRecord struct {
	id, workspace, app, workload, release uuid.UUID
	container                             uuid.UUID
	method, path                          string
	status                                int
	callback                              bool
	started                               time.Time
	duration                              time.Duration
	requestBytes, responseBytes           int64
}

// ErrRequestNotFound means no such request in the workspace.
var ErrRequestNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "request not found"}

type recordingWriter struct {
	http.ResponseWriter
	status int
	bytes  atomic.Int64
}

func (w *recordingWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes.Add(int64(n))
	return n, err
}

// Hijack takes over the connection of an upgraded exchange. What the
// workload then sends the client is the response's bytes.
func (w *recordingWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, fmt.Errorf("take over the connection: %w", err)
	}
	w.status = http.StatusSwitchingProtocols
	return &countedConn{Conn: conn, sent: &w.bytes}, rw, nil
}

// Unwrap lets http.ResponseController reach the connection.
func (w *recordingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type countingBody struct {
	io.ReadCloser
	n int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	return n, err
}

func (e *Edge) serveRecorded(w http.ResponseWriter, r *http.Request, t target, serve func(http.ResponseWriter, *http.Request, *requestRecord)) {
	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New()
	}
	path := r.URL.Path
	if len(path) > maxPathLength {
		path = path[:maxPathLength]
	}
	rec := requestRecord{
		id: id, workspace: uuid.UUID(t.workload.workspace), app: t.workload.appID, workload: t.workload.id, release: t.release.id,
		method: r.Method, path: path, started: time.Now(), callback: t.release.spec.CallbackUrl != nil,
	}
	rw := &recordingWriter{ResponseWriter: w}
	rw.Header().Set(RequestIDHeader, id.String())
	rw.Header().Add("Access-Control-Expose-Headers", RequestIDHeader)
	var body *countingBody
	if r.Body != nil && r.Body != http.NoBody {
		body = &countingBody{ReadCloser: r.Body}
		r.Body = body
	}
	defer func() {
		rec.duration = time.Since(rec.started)
		rec.status = rw.status
		if rec.status == 0 {
			rec.status = statusClientClosed
		}
		rec.responseBytes = rw.bytes.Load()
		if body != nil {
			rec.requestBytes = body.n
		}
		e.queueRecord(rec)
	}()
	serve(rw, r, &rec)
}

func (e *Edge) queueRecord(rec requestRecord) {
	select {
	case e.records <- rec:
	default:
		e.droppedRecords.Add(1)
	}
}

func (e *Edge) writeRequests(ctx context.Context) {
	records := make([]requestRecord, 0, requestBatch)
	var retryAt time.Time
	prunedAt := time.Now()
	tcp := map[periodKey]int64{}
	take := func(rec requestRecord) (time.Duration, bool) {
		records = append(records, rec)
		if len(records) >= requestBatch {
			return 0, true
		}
		return callbackFlush, rec.callback
	}
	write := func(ctx context.Context, final bool) {
		if final {
			retryAt = time.Time{}
		} else if time.Since(prunedAt) >= pruneInterval {
			e.prune(ctx)
			prunedAt = time.Now()
		}
		period := time.Now().UTC().Truncate(billing.MeteringPeriod)
		for key, sent := range e.tcpFlows.drain() {
			tcp[periodKey{key, period}] += sent
		}
		if len(records)+len(tcp) == 0 || time.Now().Before(retryAt) {
			return
		}
		if err := e.insertRequests(ctx, records, tcp); err != nil {
			if ctx.Err() == nil {
				e.logger.WarnContext(ctx, "write request records; retrying", "records", len(records), "error", err)
			}
			retryAt = time.Now().Add(e.requestFlush)
			if over := len(records) - requestQueue; over > 0 {
				records = append(records[:0], records[over:]...)
				e.droppedRecords.Add(int64(over))
			}
			return
		}
		records = records[:0]
		clear(tcp)
		if dropped := e.droppedRecords.Swap(0); dropped > 0 {
			e.logger.WarnContext(ctx, "request records dropped", "records", dropped)
		}
	}
	batch.Run(ctx, e.records, e.requestFlush, finalFlush, take, write)
}

func (e *Edge) prune(ctx context.Context) {
	stop := time.Now().Add(pruneBudget)
	for time.Now().Before(stop) {
		n, err := e.queries.PruneRequests(ctx, pruneBatch)
		if err != nil {
			if ctx.Err() == nil {
				e.logger.WarnContext(ctx, "prune request records", "error", err)
			}
			return
		}
		if n < pruneBatch {
			break
		}
	}
	for time.Now().Before(stop) {
		n, err := e.execution.PruneLogs(ctx, pruneBatch)
		if err != nil {
			if ctx.Err() == nil {
				e.logger.WarnContext(ctx, "prune logs", "error", err)
			}
			return
		}
		if n < pruneBatch {
			return
		}
	}
}

func (e *Edge) insertRequests(ctx context.Context, batch []requestRecord, tcp map[periodKey]int64) error {
	p := InsertRequestsParams{}
	for _, rec := range batch {
		p.Ids = append(p.Ids, rec.id)
		p.WorkspaceIds = append(p.WorkspaceIds, rec.workspace)
		p.WorkloadIds = append(p.WorkloadIds, rec.workload)
		p.ReleaseIds = append(p.ReleaseIds, rec.release)
		p.ContainerIds = append(p.ContainerIds, rec.container)
		p.Methods = append(p.Methods, rec.method)
		p.Paths = append(p.Paths, rec.path)
		p.Statuses = append(p.Statuses, arith.ClampInt32(rec.status))
		p.StartedAts = append(p.StartedAts, rec.started)
		p.Durations = append(p.Durations, rec.duration.Milliseconds())
		p.RequestBytes = append(p.RequestBytes, rec.requestBytes)
		p.ResponseBytes = append(p.ResponseBytes, rec.responseBytes)
	}
	// The records, their callbacks and the egress they and the TCP
	// connections carry commit together, so a batch written again after a
	// failure never counts its bytes twice or calls back twice.
	err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		if len(batch) > 0 {
			var err error
			if p.ExpiresAts, err = expiries(ctx, tx, batch); err != nil {
				return err
			}
			if err := e.insertRecords(ctx, tx, p); err != nil {
				return err
			}
		}
		for _, egress := range egressOf(batch, tcp) {
			if err := billing.RecordEgress(ctx, tx, egress); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("write request records: %w", err)
	}
	return nil
}

// expiries are when each record's retention ends, by its workspace's plan. A
// workspace deleted since has no plan; its records are skipped with its
// releases.
func expiries(ctx context.Context, tx pgx.Tx, batch []requestRecord) ([]time.Time, error) {
	kept := map[uuid.UUID]time.Duration{}
	out := make([]time.Time, len(batch))
	for n, rec := range batch {
		retention, known := kept[rec.workspace]
		if !known {
			var err error
			retention, err = billing.Retention(ctx, tx, rec.workspace)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, fmt.Errorf("read request retention: %w", err)
			}
			kept[rec.workspace] = retention
		}
		out[n] = rec.started.Add(retention)
	}
	return out, nil
}

func (e *Edge) insertRecords(ctx context.Context, tx pgx.Tx, p InsertRequestsParams) error {
	q := e.queries.WithTx(tx)
	if err := q.InsertRequests(ctx, p); err != nil {
		return fmt.Errorf("insert request records: %w", err)
	}
	callbacks, err := q.InsertRequestCallbacks(ctx, InsertRequestCallbacksParams{Ids: p.Ids, MaxPending: maxPendingCallbacks})
	if err != nil {
		return fmt.Errorf("insert request callbacks: %w", err)
	}
	if callbacks.Dropped > 0 {
		e.logger.WarnContext(ctx, "request callbacks dropped: their release has the most waiting", "callbacks", callbacks.Dropped, "max_pending", maxPendingCallbacks)
	}
	if callbacks.Queued > 0 {
		return database.Notify(ctx, tx, database.ChannelCallback, "")
	}
	return nil
}

// ListRequests returns an app's requests, newest first, optionally of one
// workload and older than before, and the cursor of the next page.
func (e *Edge) ListRequests(ctx context.Context, workspace identity.WorkspaceID, app string, name *string, before *uuid.UUID, limit int) ([]apitypes.HttpRequest, *uuid.UUID, error) {
	size := database.PageSize[int32](limit)
	rows, err := e.queries.ListRequests(ctx, ListRequestsParams{
		WorkspaceID: uuid.UUID(workspace), AppName: app, Name: name, Before: before, MaxRows: size + 1,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list requests: %w", err)
	}
	var next *uuid.UUID
	rows, more := database.Page(rows, size)
	if more {
		next = &rows[len(rows)-1].ID
	}
	out := make([]apitypes.HttpRequest, len(rows))
	for n, row := range rows {
		out[n] = requestOut(row)
	}
	return out, next, nil
}

// Request returns one request of the workspace.
func (e *Edge) Request(ctx context.Context, workspace identity.WorkspaceID, id uuid.UUID) (apitypes.HttpRequest, error) {
	row, err := e.queries.GetRequest(ctx, GetRequestParams{ID: id, WorkspaceID: uuid.UUID(workspace)})
	if errors.Is(err, pgx.ErrNoRows) {
		return apitypes.HttpRequest{}, ErrRequestNotFound
	}
	if err != nil {
		return apitypes.HttpRequest{}, fmt.Errorf("read request: %w", err)
	}
	return requestOut(ListRequestsRow(row)), nil
}

func requestOut(row ListRequestsRow) apitypes.HttpRequest {
	out := apitypes.HttpRequest{
		Id: row.ID, App: row.AppName, Name: row.Name, Kind: apitypes.WorkloadKind(row.Kind), ReleaseId: row.ReleaseID,
		ContainerId: row.ContainerID, Method: row.Method, Path: row.Path, Status: int(row.Status),
		StartedAt: row.StartedAt, DurationMs: row.DurationMs, RequestBytes: row.RequestBytes, ResponseBytes: row.ResponseBytes,
	}
	if row.Version != nil {
		v := int(*row.Version)
		out.Version = &v
	}
	return out
}

type periodKey struct {
	egressKey
	period time.Time
}

// egressOf totals the responses' and the TCP connections' bytes per
// workload and quarter, in one order every edge shares so concurrent
// writers lock the quarters' rows alike.
func egressOf(batch []requestRecord, tcp map[periodKey]int64) []billing.Egress {
	totals := make(map[periodKey]int64, len(tcp)+len(batch))
	maps.Copy(totals, tcp)
	for _, rec := range batch {
		k := periodKey{egressKey{rec.workspace, rec.app, rec.workload}, rec.started.UTC().Truncate(billing.MeteringPeriod)}
		totals[k] += rec.responseBytes
	}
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

// Package observability answers questions about what already happened:
// container metrics, start stages and lifecycles, task timelines and call
// graphs, workload performance, account metrics and the live change stream.
// It reads the rows execution and control commit and keeps only what it
// measures itself, metric samples and start stages; it decides nothing about
// tasks or containers.
package observability

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

var (
	// ErrNotFound means the task, container or deployment is not in the
	// workspace.
	ErrNotFound error = &apitypes.Error{Code: apitypes.NotFound, Message: "not found"}
	// ErrInvalidRange means a time range is empty, reversed or holds too
	// many buckets.
	ErrInvalidRange = errors.New("invalid time range")
)

const (
	maxBuckets = 500
	maxRange   = 31 * 24 * time.Hour
)

type Observability struct {
	pool    *pgxpool.Pool
	queries *Queries
	logger  *slog.Logger
	ingest  ingestQueue
	started *startedQueue
}

// NewObservability returns the owner over pool. registerer receives the
// ingest collectors; nil skips them.
func NewObservability(pool *pgxpool.Pool, registerer prometheus.Registerer, logger *slog.Logger) *Observability {
	return &Observability{
		pool: pool, queries: New(pool), logger: logger,
		ingest: newIngestQueue(registerer), started: newStartedQueue(registerer),
	}
}

// idFloor is a uuidv7 that sorts before every id PostgreSQL's uuidv7()
// generates at or after t. Ids and created_at come from the same clock a
// moment apart, so ranges read id indexes within idSlack of the range and
// then filter on created_at.
func idFloor(t time.Time) uuid.UUID {
	var id uuid.UUID
	ms := t.UnixMilli()
	if ms < 0 {
		ms = 0
	}
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(ms))
	copy(id[:6], b[2:])
	return id
}

const idSlack = time.Minute

type span struct {
	start, end time.Time
	width      time.Duration
}

func (s span) fromID() uuid.UUID { return idFloor(s.start.Add(-idSlack)) }
func (s span) toID() uuid.UUID   { return idFloor(s.end.Add(idSlack)) }

func (s span) interval() pgtype.Interval { return interval(s.width) }

func interval(d time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: d.Microseconds(), Valid: true}
}

func (s span) buckets() []time.Time {
	var out []time.Time
	for t := s.start; t.Before(s.end); t = t.Add(s.width) {
		out = append(out, t)
	}
	return out
}

func alignedSpan(start, end *time.Time, width time.Duration, defaultBuckets int, now time.Time) (span, error) {
	if width <= 0 {
		return span{}, fmt.Errorf("%w: the bucket width must be positive", ErrInvalidRange)
	}
	e := now
	if end != nil {
		e = *end
	}
	if aligned := floorEpoch(e, width); !aligned.Equal(e) {
		e = aligned.Add(width)
	}
	s := e.Add(-time.Duration(min(defaultBuckets, int(maxRange/width))) * width)
	if start != nil {
		s = floorEpoch(*start, width)
	}
	if !s.Before(e) {
		return span{}, fmt.Errorf("%w: start must be before end", ErrInvalidRange)
	}
	if e.Sub(s) > maxRange {
		return span{}, fmt.Errorf("%w: the range exceeds 31 days", ErrInvalidRange)
	}
	if n := e.Sub(s) / width; n > maxBuckets {
		return span{}, fmt.Errorf("%w: %d buckets exceed %d; widen window_seconds", ErrInvalidRange, n, maxBuckets)
	}
	return span{start: s.UTC(), end: e.UTC(), width: width}, nil
}

// floorEpoch matches PostgreSQL's date_bin with origin to_timestamp(0).
func floorEpoch(t time.Time, width time.Duration) time.Time {
	epoch := time.Unix(0, 0).UTC()
	d := t.Sub(epoch)
	floored := d - d%width
	if d%width < 0 {
		floored -= width
	}
	return epoch.Add(floored)
}

func exactSpan(start, end *time.Time, def time.Duration, now time.Time) (span, error) {
	e := now
	if end != nil {
		e = *end
	}
	s := e.Add(-def)
	if start != nil {
		s = *start
	}
	if !s.Before(e) {
		return span{}, fmt.Errorf("%w: start must be before end", ErrInvalidRange)
	}
	if e.Sub(s) > maxRange {
		return span{}, fmt.Errorf("%w: the range exceeds 31 days", ErrInvalidRange)
	}
	return span{start: s.UTC(), end: e.UTC()}, nil
}

package database

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Channel names a NOTIFY channel. A payload is one or more keys, usually
// resource ids, joined by a newline, which no key may contain.
type Channel string

const payloadSeparator = "\n"

const (
	// ChannelHost wakes the session serving a host; payload is the host id.
	ChannelHost Channel = "lc_host"
	// ChannelPodNames wakes the session serving a host to name its
	// containers' pods again; payload is the host id.
	ChannelPodNames Channel = "lc_pod_names"
	// ChannelExecution wakes execution planning; payload is a release id.
	ChannelExecution Channel = "lc_execution"
	// ChannelTask wakes waiters on a task; payload is the task id.
	ChannelTask Channel = "lc_task"
	// ChannelTaskFinished wakes waiters on many tasks when one reaches a
	// terminal status; payload is the task id.
	ChannelTaskFinished Channel = "lc_task_finished"
	// ChannelClaim wakes claims waiting for a release's queued tasks.
	ChannelClaim Channel = "lc_claim"
	// ChannelLogs wakes followers of a workload's or container's logs;
	// payload is the workload or container id.
	ChannelLogs Channel = "lc_logs"
	// ChannelImageBuild wakes build waiters, log followers and build
	// recovery when a build or its container changes; payload is the build id.
	ChannelImageBuild Channel = "lc_image_build"
	// ChannelImageBuildLog wakes followers of a build's output.
	ChannelImageBuildLog Channel = "lc_image_build_log"
	// ChannelContainerOp wakes waiters on a memory snapshot or a filesystem
	// image when its host reports it; payload is its id.
	ChannelContainerOp Channel = "lc_container_op"
	// ChannelCallback wakes callback delivery when callbacks are queued.
	ChannelCallback    Channel = "lc_callback"
	ChannelBlockVolume Channel = "lc_block_volume"
	ChannelDatabase    Channel = "lc_database"
)

// Listener holds one connection that LISTENs on a fixed set of channels and
// wakes subscribers. A wake means "re-read durable state"; it carries no data.
// Notifications sent while disconnected are lost, so a reconnect wakes every
// subscriber that did not subscribe with Notified.
type Listener struct {
	// Reconnect is how long Run waits before it connects again after a
	// connection failure. NewListener sets DefaultReconnect; change it
	// before Run.
	Reconnect time.Duration

	pool     *pgxpool.Pool
	channels []Channel
	logger   *slog.Logger

	mu   sync.Mutex
	subs map[subKey]map[chan struct{}]onReconnect
}

type subKey struct {
	channel Channel
	payload string
}

// DefaultReconnect is the wait between a failed listener connection and the
// next.
const DefaultReconnect = time.Second

// NewListener creates a listener for channels. Run must be started to deliver
// wake-ups.
func NewListener(pool *pgxpool.Pool, logger *slog.Logger, channels ...Channel) *Listener {
	return &Listener{
		Reconnect: DefaultReconnect,
		pool:      pool,
		channels:  channels,
		logger:    logger,
		subs:      map[subKey]map[chan struct{}]onReconnect{},
	}
}

// Require returns an error naming those of channels the listener does not
// listen on.
func (l *Listener) Require(channels ...Channel) error {
	var missing []string
	for _, c := range channels {
		if !slices.Contains(l.channels, c) {
			missing = append(missing, string(c))
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("the listener does not listen on %s", strings.Join(missing, ", "))
	}
	return nil
}

// Subscribe returns a channel that receives a value after a notification on
// channel with any of these payloads, an empty payload standing for any.
// Wakes coalesce: the channel holds at most one pending value. Call cancel to
// stop.
func (l *Listener) Subscribe(channel Channel, payloads ...string) (wake <-chan struct{}, cancel func()) {
	return l.subscribe(wakeOnReconnect, channel, payloads)
}

// Notified is Subscribe without the wake after a reconnect. It is for
// subscribers too many to wake at once, each of which bounds what it misses
// by reading durable state on a schedule of its own.
func (l *Listener) Notified(channel Channel, payloads ...string) (wake <-chan struct{}, cancel func()) {
	return l.subscribe(sleepThroughReconnect, channel, payloads)
}

type onReconnect bool

const (
	wakeOnReconnect       onReconnect = true
	sleepThroughReconnect onReconnect = false
)

type wakeCause int

const (
	causeNotified wakeCause = iota
	causeReconnected
)

func (l *Listener) subscribe(reconnect onReconnect, channel Channel, payloads []string) (wake <-chan struct{}, cancel func()) {
	sub := make(chan struct{}, 1)
	l.mu.Lock()
	for _, payload := range payloads {
		key := subKey{channel: channel, payload: payload}
		set, ok := l.subs[key]
		if !ok {
			set = map[chan struct{}]onReconnect{}
			l.subs[key] = set
		}
		set[sub] = reconnect
	}
	l.mu.Unlock()
	return sub, func() {
		l.mu.Lock()
		for _, payload := range payloads {
			key := subKey{channel: channel, payload: payload}
			delete(l.subs[key], sub)
			if len(l.subs[key]) == 0 {
				delete(l.subs, key)
			}
		}
		l.mu.Unlock()
	}
}

// Run listens until ctx ends, reconnecting after connection failures.
func (l *Listener) Run(ctx context.Context) error {
	return Listen(ctx, ListenLoop{
		Pool: l.pool, Logger: l.logger, Name: "database", Channels: l.channels, Reconnect: l.Reconnect,
		Lost: l.wakeAll,
		Serve: func(ctx context.Context, conn *pgx.Conn) error {
			l.wakeAll()
			for {
				notification, err := conn.WaitForNotification(ctx)
				if err != nil {
					return fmt.Errorf("wait for notification: %w", err)
				}
				l.wake(Channel(notification.Channel), notification.Payload)
			}
		},
	})
}

// ListenLoop is one LISTEN session that reconnects. PostgreSQL drops
// notifications sent while no session listens, so Serve first re-reads what
// they announce, and Lost runs after each connection ends.
type ListenLoop struct {
	Pool      *pgxpool.Pool
	Logger    *slog.Logger
	Name      string
	Channels  []Channel
	Reconnect time.Duration
	Lost      func()
	Serve     func(ctx context.Context, conn *pgx.Conn) error
}

func Listen(ctx context.Context, loop ListenLoop) error {
	for {
		err := loop.session(ctx)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // Cancellation is the normal stop.
		}
		loop.Logger.WarnContext(ctx, "listener disconnected", "listener", loop.Name, "error", err)
		if loop.Lost != nil {
			loop.Lost()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(loop.Reconnect):
		}
	}
}

func (loop ListenLoop) session(ctx context.Context) error {
	pooled, err := loop.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire listener connection: %w", err)
	}
	// A listening connection must not return to the pool with LISTEN active.
	conn := pooled.Hijack()
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	for _, channel := range loop.Channels {
		if _, err := conn.Exec(ctx, "listen "+pgx.Identifier{string(channel)}.Sanitize()); err != nil {
			return fmt.Errorf("listen %s: %w", channel, err)
		}
	}
	return loop.Serve(ctx, conn)
}

func (l *Listener) wake(channel Channel, payload string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if payload != "" {
		for id := range strings.SplitSeq(payload, payloadSeparator) {
			l.wakeKey(subKey{channel: channel, payload: id}, causeNotified)
		}
	}
	l.wakeKey(subKey{channel: channel}, causeNotified)
}

func (l *Listener) wakeKey(key subKey, cause wakeCause) {
	for sub, reconnect := range l.subs[key] {
		if cause == causeReconnected && reconnect == sleepThroughReconnect {
			continue
		}
		select {
		case sub <- struct{}{}:
		default:
		}
	}
}

func (l *Listener) wakeAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key := range l.subs {
		l.wakeKey(key, causeReconnected)
	}
}

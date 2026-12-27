package lazycloud

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"math"
	"os"
	"sync"
	"unicode/utf8"

	"github.com/AmbientWare/lazycloud-go/internal/runnerproto"
)

const maxHeldOutput = 64 << 10

type routedOutput struct {
	connection     *connection
	header         runnerproto.Output
	mu             sync.Mutex
	stdout, stderr []byte
	closed         bool
}

func (c *connection) routedOutput(header runnerproto.Output) *routedOutput {
	return &routedOutput{connection: c, header: header}
}

type routedWriter struct {
	output *routedOutput
	stream runnerproto.OutputStream
}

func (w routedWriter) Write(p []byte) (int, error) {
	o := w.output
	o.mu.Lock()
	defer o.mu.Unlock()
	held, process := &o.stdout, os.Stdout
	if w.stream == runnerproto.Stderr {
		held, process = &o.stderr, os.Stderr
	}
	if o.closed {
		return process.Write(p) //nolint:wrapcheck // A writer returns its stream's error.
	}
	*held = append(*held, p...)
	ready := bytes.LastIndexByte(*held, '\n') + 1
	if ready == 0 && len(*held) >= maxHeldOutput {
		ready = wholeRunes(*held)
	}
	err := o.send(w.stream, (*held)[:ready])
	*held = append([]byte(nil), (*held)[ready:]...)
	return len(p), err
}

func (o *routedOutput) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	_ = o.send(runnerproto.Stdout, o.stdout)
	_ = o.send(runnerproto.Stderr, o.stderr)
}

func (o *routedOutput) send(stream runnerproto.OutputStream, text []byte) error {
	header := o.header
	header.Stream = stream
	text = bytes.ToValidUTF8(text, []byte("\uFFFD"))
	for len(text) > 0 {
		chunk := text
		if len(chunk) > runnerproto.MaxOutputBytes {
			chunk = chunk[:wholeRunes(chunk[:runnerproto.MaxOutputBytes])]
		}
		if err := o.connection.send(header, chunk); err != nil {
			return err
		}
		text = text[len(chunk):]
	}
	return nil
}

func wholeRunes(text []byte) int {
	for start := len(text) - 1; start >= max(0, len(text)-utf8.UTFMax); start-- {
		if utf8.RuneStart(text[start]) {
			if utf8.FullRune(text[start:]) {
				return len(text)
			}
			return start
		}
	}
	return len(text)
}

func withAttempt(ctx context.Context, taskID, rootTaskID string, output *routedOutput) context.Context {
	a := attempt{taskID: taskID, rootTaskID: rootTaskID}
	if output != nil {
		a.output = routedWriter{output, runnerproto.Stdout}
		a.errors = routedWriter{output, runnerproto.Stderr}
	}
	return context.WithValue(ctx, attemptKey{}, a)
}

type logHandler struct {
	with func(slog.Handler) slog.Handler
}

var standardLogger = slog.Default() //nolint:gochecknoglobals // Never written; only package initialization sees it.

func routeLogs() {
	if slog.Default() != standardLogger {
		return
	}
	writer, flags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(logHandler{with: func(h slog.Handler) slog.Handler { return h }}))
	// SetDefault sends the log package through slog; it keeps its own form.
	log.SetOutput(writer)
	log.SetFlags(flags)
}

func (h logHandler) to(w io.Writer) slog.Handler {
	return h.with(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.Level(math.MinInt)}))
}

// Enabled is what the standard logger answers, which slog.SetLogLoggerLevel
// changes.
func (h logHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return standardLogger.Enabled(ctx, level)
}

func (h logHandler) Handle(ctx context.Context, record slog.Record) error {
	return h.to(ErrorOutput(ctx)).Handle(ctx, record) //nolint:wrapcheck // A handler returns its writer's error.
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logHandler{with: func(next slog.Handler) slog.Handler { return h.with(next).WithAttrs(attrs) }}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{with: func(next slog.Handler) slog.Handler { return h.with(next).WithGroup(name) }}
}

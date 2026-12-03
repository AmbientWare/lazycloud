package imagefstest

import (
	"context"
	"log/slog"
	"sync/atomic"
)

// LogCount is a slog handler that counts the records logged with Message.
type LogCount struct {
	Message string
	n       atomic.Int64
}

// N is how many records carried Message.
func (c *LogCount) N() int64 { return c.n.Load() }

func (c *LogCount) Enabled(context.Context, slog.Level) bool { return true }
func (c *LogCount) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *LogCount) WithGroup(string) slog.Handler            { return c }

func (c *LogCount) Handle(_ context.Context, r slog.Record) error {
	if r.Message == c.Message {
		c.n.Add(1)
	}
	return nil
}

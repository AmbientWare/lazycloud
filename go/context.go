package lazycloud

import (
	"context"
	"io"
	"os"
)

type attemptKey struct{}

type attempt struct {
	taskID, rootTaskID string
	output, errors     io.Writer
}

func attemptOf(ctx context.Context) attempt {
	a, _ := ctx.Value(attemptKey{}).(attempt)
	return a
}

// CurrentTaskID is the task ctx's handler runs for, or empty outside one.
func CurrentTaskID(ctx context.Context) string { return attemptOf(ctx).taskID }

// CurrentRootTaskID is the task that started the call graph CurrentTaskID
// belongs to: the task itself when no other task called it.
func CurrentRootTaskID(ctx context.Context) string { return attemptOf(ctx).rootTaskID }

// Output is where a handler writes its task's or request's log. Anything a
// function prints is its task's log too, except where several calls share a
// process (InProcess, endpoints, web apps and realtime handlers): there only
// Output, and slog calls given ctx, are known to belong to one of them.
func Output(ctx context.Context) io.Writer {
	if a := attemptOf(ctx); a.output != nil {
		return a.output
	}
	return os.Stdout
}

// ErrorOutput is Output for standard error.
func ErrorOutput(ctx context.Context) io.Writer {
	if a := attemptOf(ctx); a.errors != nil {
		return a.errors
	}
	return os.Stderr
}

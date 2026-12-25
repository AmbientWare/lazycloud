package lazycloud

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const pendingPoll = time.Second

type outputKey struct{}

// WithOutput makes calls given the returned context print what the remote
// side prints to w. Without it that goes to standard error, and inside a
// container nowhere unless Attach asks for it. Several calls may write to w at
// once, and an error from it ends the call.
func WithOutput(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, outputKey{}, w)
}

// callOutput is where a call or an image build prints what the remote side
// prints.
func callOutput(ctx context.Context) io.Writer {
	if !IsLocal() {
		return chosenOutput(ctx, io.Discard)
	}
	return chosenOutput(ctx, os.Stderr)
}

// chosenOutput is WithOutput's writer, or standard without one.
func chosenOutput(ctx context.Context, standard io.Writer) io.Writer {
	if w, ok := ctx.Value(outputKey{}).(io.Writer); ok {
		return w
	}
	return standard
}

func printEntry(w io.Writer, entry LogEntry) error {
	text := strings.TrimSuffix(entry.Data, "\n") + "\n"
	if _, err := io.WriteString(w, text); err != nil {
		return fmt.Errorf("print remote output: %w", err)
	}
	return nil
}

// PendingReason is why a queued task has not started.
type PendingReason = api.TaskPendingReason

const (
	PendingCapacityBusy        PendingReason = api.TaskPendingReasonCapacityBusy
	PendingCapacityLimit       PendingReason = api.TaskPendingReasonCapacityLimit
	PendingCapacityUnavailable PendingReason = api.TaskPendingReasonCapacityUnavailable
	PendingDependencies        PendingReason = api.TaskPendingReasonDependencies
	PendingProvisioningCompute PendingReason = api.TaskPendingReasonProvisioningCompute
	PendingQueued              PendingReason = api.TaskPendingReasonQueued
	PendingRetry               PendingReason = api.TaskPendingReasonRetry
	PendingStartingContainer   PendingReason = api.TaskPendingReasonStartingContainer
)

// PendingProgress is why a task has not started, or has an empty Reason once
// it did.
type PendingProgress struct {
	TaskID  string
	Reason  PendingReason
	Message string
	// Since is when Reason became the reason, PendingSince when the task began
	// to wait.
	Since        time.Time
	PendingSince time.Time
}

type progressKey struct{}

// WithProgress makes calls and waits given the returned context report why
// their tasks are still queued, each time the reason changes.
func WithProgress(ctx context.Context, report func(PendingProgress)) context.Context {
	return context.WithValue(ctx, progressKey{}, report)
}

// progressOf reports one task's pending reason when it changes. A nil one
// means nobody asked.
type progressOf struct {
	report func(PendingProgress)
	last   PendingProgress
}

func observedProgress(ctx context.Context, task uuid.UUID) *progressOf {
	report, _ := ctx.Value(progressKey{}).(func(PendingProgress))
	if report == nil {
		return nil
	}
	return &progressOf{report: report, last: PendingProgress{TaskID: task.String()}}
}

func (p *progressOf) update(pending *api.TaskPendingProgress) {
	if p == nil {
		return
	}
	now := PendingProgress{TaskID: p.last.TaskID}
	if pending != nil {
		now.Reason, now.Message = pending.Reason, pending.Message
		now.Since, now.PendingSince = pending.Since, pending.PendingSince
	}
	if now != p.last {
		p.last = now
		p.report(now)
	}
}

// watchQueued reports a task's pending reason until it starts or the returned
// function, which waits for the watch to end, is called.
func (t taskRef) watchQueued(ctx context.Context) func() {
	progress := observedProgress(ctx, t.id)
	if progress == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for pause(ctx, pendingPoll) == nil {
			view, err := t.view(ctx, 0)
			if err != nil {
				// The call reads the same task and reports what is wrong.
				return
			}
			progress.update(view.Pending)
			if view.Status != TaskQueued {
				return
			}
		}
	}()
	return func() {
		cancel()
		<-ended
		progress.update(nil)
	}
}

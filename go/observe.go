package lazycloud

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	pendingPoll   = time.Second
	pendingNotice = 5 * time.Second
)

type outputKey struct{}

// WithRemoteOutput makes calls given the returned context print to w what the
// remote side prints, and how builds, uploads and calls go. Without it that goes
// to standard error, and inside a container nowhere unless Attach asks for it.
// Several calls may write to w at once, and an error from it ends the call.
func WithRemoteOutput(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, outputKey{}, w)
}

func callOutput(ctx context.Context) io.Writer {
	if !IsLocal() {
		return chosenOutput(ctx, io.Discard)
	}
	return chosenOutput(ctx, os.Stderr)
}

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

type callReport struct {
	mu      sync.Mutex
	w       io.Writer
	started time.Time
	noticed TaskPending
}

func newCallReport(ctx context.Context) *callReport {
	w := callOutput(ctx)
	if w == io.Discard {
		return nil
	}
	return &callReport{w: w, started: time.Now()}
}

func (r *callReport) entry(entry LogEntry) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return printEntry(r.w, entry)
}

func (r *callReport) pending(task string, pending *TaskPending) {
	if r == nil || pending == nil || time.Since(pending.PendingSince) < pendingNotice {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := *pending; now.Reason != r.noticed.Reason || now.Message != r.noticed.Message {
		r.noticed = now
		r.step("·", task+" pending: "+pending.Message, time.Since(pending.PendingSince))
	}
}

func (r *callReport) ended(task, outcome string) {
	if r == nil {
		return
	}
	mark := "✗"
	if outcome == string(TaskSucceeded) {
		mark = "✓"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.step(mark, task+" "+outcome, time.Since(r.started))
}

func (r *callReport) step(mark, text string, took time.Duration) {
	_, _ = fmt.Fprintf(r.w, "%s %-11s %s %7s\n", mark, "Task", text, shortTime(took))
}

func shortTime(took time.Duration) string {
	switch {
	case took < 10*time.Second:
		return fmt.Sprintf("%.1fs", took.Seconds())
	case took < time.Minute:
		return fmt.Sprintf("%ds", int(took.Seconds()))
	case took < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(took.Minutes()), int(took.Seconds())%60)
	}
	return fmt.Sprintf("%dh %02dm", int(took.Hours()), int(took.Minutes())%60)
}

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

type progressOf struct {
	report func(PendingProgress)
	last   PendingProgress
}

func observedProgress(ctx context.Context, task string) *progressOf {
	report, _ := ctx.Value(progressKey{}).(func(PendingProgress))
	if report == nil {
		return nil
	}
	return &progressOf{report: report, last: PendingProgress{TaskID: task}}
}

func (p *progressOf) update(pending *TaskPending) {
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

func (t taskRef) watchQueued(ctx context.Context, report *callReport) func() {
	progress := observedProgress(ctx, t.id)
	if progress == nil && report == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for pause(ctx, pendingPoll) == nil {
			view, err := t.view(ctx, 0)
			if err != nil {
				return
			}
			progress.update(view.Pending)
			report.pending(t.id, view.Pending)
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

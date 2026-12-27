// Package delivery sends one run's report to each channel at most once, across
// retries.
package delivery

import (
	"context"
	"errors"
	"fmt"
	"slices"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"weekly-reports/internal/report"
)

// Run is the report one run built and the channels that have accepted it.
type Run struct {
	Report    report.Report `json:"report"`
	Delivered []string      `json:"delivered"`
}

// Runs is the map that holds them, by task ID.
type Runs = lazycloud.Map[Run]

// Channel is somewhere a report goes.
type Channel struct {
	Name string
	Send func(context.Context, report.Report) error
}

// SendOnce builds the run's report once and sends it to every channel that
// lacks it.
//
// The report is saved before anything is sent, and each channel is recorded
// once it accepts the report. A retry of the same run sends the saved report to
// the channels that failed and skips the ones that already have it.
func SendOnce(ctx context.Context, runs Runs, id string, build func(context.Context) (report.Report, error), channels ...Channel) (Run, error) {
	run, started, err := runs.Get(ctx, id)
	if err != nil {
		return run, err
	}
	if !started {
		if run.Report, err = build(ctx); err != nil {
			return run, err
		}
		if err := runs.Set(ctx, id, run); err != nil {
			return run, err
		}
	}
	var failures []error
	for _, channel := range channels {
		if slices.Contains(run.Delivered, channel.Name) {
			continue
		}
		if err := channel.Send(ctx, run.Report); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", channel.Name, err))
			continue
		}
		run.Delivered = append(run.Delivered, channel.Name)
		if err := runs.Set(ctx, id, run); err != nil {
			return run, err
		}
	}
	return run, errors.Join(failures...)
}

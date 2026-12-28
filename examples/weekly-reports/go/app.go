// Weekly-reports sends a report from Postgres by email and Slack every Monday.
//
// Store the secrets with `go run . configure`, then deploy with
// `lazycloud deploy`.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"weekly-reports/internal/database"
	"weekly-reports/internal/delivery"
	"weekly-reports/internal/report"
)

var app = lazycloud.NewApp("weekly_reports")

var (
	databaseURL     = lazycloud.Secret{Name: "DATABASE_URL"}
	openAIKey       = lazycloud.Secret{Name: "OPENAI_API_KEY"}
	resendAPIKey    = lazycloud.Secret{Name: "RESEND_API_KEY"}
	slackWebhookURL = lazycloud.Secret{Name: "SLACK_WEBHOOK_URL"}
	emailFrom       = lazycloud.Secret{Name: "REPORT_EMAIL_FROM"}
	emailTo         = lazycloud.Secret{Name: "REPORT_EMAIL_TO"}
)

var runs = delivery.Runs{Name: "weekly-reports-runs"}

type weekInput struct {
	// WeekStart is the Monday the week starts on, such as 2026-11-23; the last
	// full week when nil.
	WeekStart *string `json:"week_start"`
}

type sendResult struct {
	Week      string   `json:"week"`
	Delivered []string `json:"delivered"`
}

var _ = app.Function("send-report", func(ctx context.Context, in weekInput) (sendResult, error) {
	// Retries keep the task ID, so a retried run sends only what the first
	// attempt did not.
	id := lazycloud.CurrentTaskID(ctx)
	email := delivery.Email{
		APIKey: os.Getenv(resendAPIKey.Name),
		From:   os.Getenv(emailFrom.Name),
		To:     strings.Split(os.Getenv(emailTo.Name), ","),
		RunID:  id,
	}
	slack := delivery.Slack{WebhookURL: os.Getenv(slackWebhookURL.Name)}
	run, err := delivery.SendOnce(ctx, runs, id,
		func(ctx context.Context) (report.Report, error) { return buildReport(ctx, in.WeekStart) },
		delivery.Channel{Name: "email", Send: email.Send},
		delivery.Channel{Name: "slack", Send: slack.Send},
	)
	return sendResult{Week: run.Report.Figures.Week.Label(), Delivered: run.Delivered}, err
}, lazycloud.FunctionOptions{
	Cron:       "0 9 * * 1",
	CPU:        0.5,
	Memory:     "512Mi",
	Timeout:    5 * time.Minute,
	Retries:    new(2),
	RetryDelay: time.Minute,
	Secrets: []string{
		databaseURL.Name,
		openAIKey.Name,
		resendAPIKey.Name,
		slackWebhookURL.Name,
		emailFrom.Name,
		emailTo.Name,
	},
})

var _ = app.Function("preview-report", func(ctx context.Context, in weekInput) (string, error) {
	built, err := buildReport(ctx, in.WeekStart)
	if err != nil {
		return "", err
	}
	return built.Text(), nil
}, lazycloud.FunctionOptions{
	CPU:     0.5,
	Memory:  "512Mi",
	Timeout: 5 * time.Minute,
	Retries: new(0),
	Secrets: []string{databaseURL.Name, openAIKey.Name},
})

func buildReport(ctx context.Context, weekStart *string) (report.Report, error) {
	week := report.LastFullWeek(time.Now())
	if weekStart != nil {
		var err error
		if week, err = report.WeekFrom(*weekStart); err != nil {
			return report.Report{}, err
		}
	}
	figures, err := database.Figures(ctx, os.Getenv(databaseURL.Name), week)
	if err != nil {
		return report.Report{}, err
	}
	commentary, err := report.WriteCommentary(ctx, os.Getenv(openAIKey.Name), figures)
	if err != nil {
		fmt.Println("building the report without commentary:", err)
		return report.Report{Figures: figures}, nil
	}
	return report.Report{Figures: figures, Commentary: &commentary}, nil
}

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	switch strings.Join(os.Args[1:], " ") {
	case "configure":
		return configure(ctx)
	case "delete-runs":
		return runs.Delete(ctx)
	}
	return errors.New("usage: go run . configure | delete-runs")
}

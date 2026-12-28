// Purchase-approvals keeps purchase requests that a teammate decides, and posts
// each decision to Slack.
//
// Store the Slack webhook URL with `go run . configure`, then deploy with
// `lazycloud deploy`.
package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"purchase-approvals/internal/purchase"
	"purchase-approvals/internal/slack"
	"purchase-approvals/internal/web"
)

var app = lazycloud.NewApp("purchase_approvals")

var slackWebhookURL = lazycloud.Secret{Name: "SLACK_WEBHOOK_URL"}

var requests = lazycloud.Map[purchase.Request]{Name: "purchase-approvals-requests"}

var notifyDecision = app.Function("notify-decision", func(ctx context.Context, request purchase.Request) (lazycloud.None, error) {
	return lazycloud.None{}, slack.PostDecision(ctx, os.Getenv(slackWebhookURL.Name), request)
}, lazycloud.FunctionOptions{
	CPU:        0.25,
	Memory:     "256Mi",
	Timeout:    30 * time.Second,
	Retries:    new(3),
	RetryDelay: 20 * time.Second,
	Secrets:    []string{slackWebhookURL.Name},
})

var _ = app.Web("approvals", web.New(&purchase.Ledger{Requests: requests}, queueNotice), lazycloud.WebOptions{
	CPU:         0.25,
	Memory:      "256Mi",
	Concurrency: 8,
	KeepWarm:    new(2 * time.Minute),
	// A second container would have its own decision lock, and two people
	// could then both decide one request.
	Autoscaler: &lazycloud.Autoscaler{MaxContainers: new(1)},
})

func queueNotice(ctx context.Context, request purchase.Request) error {
	_, err := notifyDecision.Spawn(ctx, request)
	return err
}

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	switch strings.Join(os.Args[1:], " ") {
	case "configure":
		return configure(ctx)
	case "delete-requests":
		return requests.Delete(ctx)
	}
	return errors.New("usage: go run . configure | delete-requests")
}

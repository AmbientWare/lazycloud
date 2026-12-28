// Company-site is a public company website with a waitlist that emails each
// signup a confirmation.
//
// Store the secrets with `go run . configure`, then deploy with
// `lazycloud deploy`.
package main

import (
	"context"
	"embed"
	"errors"
	"os"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"company-site/internal/resend"
	"company-site/internal/waitlist"
	"company-site/internal/web"
)

var app = lazycloud.NewApp("company_site")

//go:embed pages pages/404.html
var pages embed.FS

var (
	resendAPIKey   = lazycloud.Secret{Name: "RESEND_API_KEY"}
	waitlistSender = lazycloud.Secret{Name: "WAITLIST_SENDER"}
)

var signups = waitlist.Signups{Name: "company-site-signups"}

type signupInput struct {
	SignupID string `json:"signup_id"`
}

var sendConfirmation = app.Function("send-confirmation", func(ctx context.Context, in signupInput) (*waitlist.Signup, error) {
	signup, ok, err := signups.Get(ctx, in.SignupID)
	if err != nil || !ok {
		return nil, err
	}
	if signup.ConfirmationSentAt != nil {
		return &signup, nil
	}
	err = resend.SendConfirmation(ctx, os.Getenv(resendAPIKey.Name), os.Getenv(waitlistSender.Name), signup)
	if err != nil {
		return nil, err
	}
	signup.ConfirmationSentAt = new(time.Now().UTC())
	return &signup, waitlist.Save(ctx, signups, signup)
}, lazycloud.FunctionOptions{
	CPU:             0.25,
	Memory:          "256Mi",
	Timeout:         time.Minute,
	Retries:         new(4),
	RetryDelay:      30 * time.Second,
	MaxPendingTasks: 200,
	Secrets:         []string{resendAPIKey.Name, waitlistSender.Name},
})

var _ = app.Function("list-signups", func(ctx context.Context, _ lazycloud.None) ([]waitlist.Signup, error) {
	return waitlist.List(ctx, signups)
}, lazycloud.FunctionOptions{
	CPU:     0.25,
	Memory:  "256Mi",
	Timeout: 5 * time.Minute,
	Retries: new(1),
})

var _ = app.Web("site", web.New(pages, signups, queueConfirmation), lazycloud.WebOptions{
	CPU:         0.25,
	Memory:      "256Mi",
	Concurrency: 16,
	KeepWarm:    new(5 * time.Minute),
	// Visitors have no access token, so the pages and the form are public.
	Authorized: new(false),
})

func queueConfirmation(ctx context.Context, signupID string) error {
	_, err := sendConfirmation.Spawn(ctx, signupInput{SignupID: signupID})
	return err
}

func main() {
	lazycloud.Main(run, app)
}

func run(ctx context.Context) error {
	switch strings.Join(os.Args[1:], " ") {
	case "configure":
		return configure(ctx)
	case "delete-signups":
		return signups.Delete(ctx)
	}
	return errors.New("usage: go run . configure | delete-signups")
}

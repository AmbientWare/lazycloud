package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// configure stores the Slack webhook URL as a workspace secret.
func configure(ctx context.Context) error {
	fmt.Print("Slack incoming webhook URL: ")
	typed, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return fmt.Errorf("read the URL: %w", err)
	}
	webhookURL := strings.TrimSpace(string(typed))
	if !strings.HasPrefix(webhookURL, "https://hooks.slack.com/") {
		return errors.New("a Slack incoming webhook URL starts with https://hooks.slack.com/")
	}
	if err := slackWebhookURL.Set(ctx, webhookURL); err != nil {
		return err
	}
	fmt.Printf("Stored %s.\n", slackWebhookURL.Name)
	return nil
}

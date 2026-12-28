package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

// configure stores the three credentials the system reads as workspace secrets.
// An empty answer keeps the value already stored.
func configure(ctx context.Context) error {
	for _, ask := range []struct {
		secret lazycloud.Secret
		prompt string
	}{
		{anthropicAPIKey, "Anthropic API key: "},
		{githubToken, "GitHub token with read and write access to contents, issues and pull requests: "},
		{githubWebhookSecret, "GitHub webhook secret: "},
	} {
		fmt.Print(ask.prompt)
		typed, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return fmt.Errorf("read %s: %w", ask.secret.Name, err)
		}
		if value := strings.TrimSpace(string(typed)); value != "" {
			if err := ask.secret.Set(ctx, value); err != nil {
				return err
			}
		}
	}
	return nil
}

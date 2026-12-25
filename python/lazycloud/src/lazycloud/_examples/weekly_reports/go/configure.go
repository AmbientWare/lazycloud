package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

// configure stores the database URL, the API keys and the email addresses as
// workspace secrets.
func configure(ctx context.Context) error {
	typed := map[lazycloud.Secret]string{}
	for _, ask := range []struct {
		secret lazycloud.Secret
		prompt string
	}{
		{databaseURL, "Postgres connection URL: "},
		{openAIKey, "OpenAI API key: "},
		{resendAPIKey, "Resend API key: "},
		{slackWebhookURL, "Slack incoming webhook URL: "},
	} {
		fmt.Print(ask.prompt)
		value, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return fmt.Errorf("read %s: %w", ask.secret.Name, err)
		}
		typed[ask.secret] = strings.TrimSpace(string(value))
	}
	lines := bufio.NewScanner(os.Stdin)
	fmt.Print("Send the email from (an address on your Resend domain): ")
	lines.Scan()
	typed[emailFrom] = strings.TrimSpace(lines.Text())
	fmt.Print("Send the email to (commas between addresses): ")
	lines.Scan()
	var recipients []string
	for address := range strings.SplitSeq(lines.Text(), ",") {
		if address = strings.TrimSpace(address); address != "" {
			recipients = append(recipients, address)
		}
	}
	typed[emailTo] = strings.Join(recipients, ",")
	if err := lines.Err(); err != nil {
		return fmt.Errorf("read the addresses: %w", err)
	}

	if url := typed[databaseURL]; !strings.HasPrefix(url, "postgres://") && !strings.HasPrefix(url, "postgresql://") {
		return errors.New("a Postgres connection URL starts with postgresql://")
	}
	if !strings.HasPrefix(typed[slackWebhookURL], "https://hooks.slack.com/") {
		return errors.New("a Slack incoming webhook URL starts with https://hooks.slack.com/")
	}
	for _, address := range append(recipients, typed[emailFrom]) {
		if len(recipients) == 0 || !strings.Contains(address, "@") {
			return errors.New("give one sender address and at least one recipient address")
		}
	}
	for secret, value := range typed {
		if err := secret.Set(ctx, value); err != nil {
			return err
		}
	}
	fmt.Println("Stored six secrets. Preview the report before it sends anything:")
	fmt.Println("lazycloud run .:preview-report")
	return nil
}

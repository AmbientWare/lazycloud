package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"golang.org/x/term"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

func configure(ctx context.Context) error {
	typed := map[lazycloud.Secret]string{}
	for _, ask := range []struct {
		secret lazycloud.Secret
		what   string
		starts []string
	}{
		{databaseURL, "Postgres connection URL", []string{"postgresql://", "postgres://"}},
		{openAIKey, "OpenAI API key", nil},
		{resendAPIKey, "Resend API key", nil},
		{slackWebhookURL, "Slack incoming webhook URL", []string{"https://hooks.slack.com/"}},
	} {
		fmt.Print(ask.what + ": ")
		read, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return fmt.Errorf("read %s: %w", ask.secret.Name, err)
		}
		value := strings.TrimSpace(string(read))
		fits := func(start string) bool { return strings.HasPrefix(value, start) }
		if ask.starts != nil && !slices.ContainsFunc(ask.starts, fits) {
			return fmt.Errorf("a %s starts with %s", ask.what, ask.starts[0])
		}
		typed[ask.secret] = value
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
	fmt.Println("lazycloud run app:preview-report")
	return nil
}

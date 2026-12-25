package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// testSender is Resend's shared sender, which delivers only to the address that
// owns the Resend account.
const testSender = "Fernhill <onboarding@resend.dev>"

// configure stores the Resend API key and the sender's address as workspace
// secrets.
func configure(ctx context.Context) error {
	fmt.Print("Resend API key: ")
	key, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return fmt.Errorf("read the key: %w", err)
	}
	apiKey := strings.TrimSpace(string(key))
	if !strings.HasPrefix(apiKey, "re_") {
		return errors.New("a Resend API key starts with re_")
	}
	fmt.Printf("Sender address [%s]: ", testSender)
	typed, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return fmt.Errorf("read the sender: %w", err)
	}
	sender := cmp.Or(strings.TrimSpace(typed), testSender)
	if !strings.Contains(sender, "@") {
		return errors.New("the sender needs an email address, such as Fernhill <hello@example.com>")
	}
	if err := resendAPIKey.Set(ctx, apiKey); err != nil {
		return err
	}
	if err := waitlistSender.Set(ctx, sender); err != nil {
		return err
	}
	fmt.Printf("Stored %s and %s.\n", resendAPIKey.Name, waitlistSender.Name)
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

func configure(ctx context.Context) error {
	fmt.Print("Stripe API key (a test-mode or restricted key works): ")
	typed, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return fmt.Errorf("read the key: %w", err)
	}
	key := strings.TrimSpace(string(typed))
	if !strings.HasPrefix(key, "sk_") && !strings.HasPrefix(key, "rk_") {
		return errors.New("a Stripe API key starts with sk_ or rk_")
	}
	if err := stripeAPIKey.Set(ctx, key); err != nil {
		return err
	}
	fmt.Printf("Stored %s.\n", stripeAPIKey.Name)
	return nil
}

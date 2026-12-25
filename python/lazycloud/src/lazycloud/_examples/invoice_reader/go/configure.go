package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

// configure stores the OpenAI API key as a workspace secret.
func configure(ctx context.Context) error {
	fmt.Print("OpenAI API key: ")
	typed, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Println()
	if err != nil {
		return fmt.Errorf("read the key: %w", err)
	}
	key := strings.TrimSpace(string(typed))
	if key == "" {
		return errors.New(openAIKey.Name + " needs a value")
	}
	if err := openAIKey.Set(ctx, key); err != nil {
		return err
	}
	fmt.Printf("Stored %s.\n", openAIKey.Name)
	return nil
}

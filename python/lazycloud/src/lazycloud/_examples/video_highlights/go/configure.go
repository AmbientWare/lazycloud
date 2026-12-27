package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"

	lazycloud "github.com/AmbientWare/lazycloud-go"

	"video-highlights/internal/callback"
)

// configure stores the bucket keys and the OpenAI API key as workspace secrets,
// and makes sure a callback signing key exists.
func configure(ctx context.Context) error {
	for _, ask := range []struct {
		secret lazycloud.Secret
		prompt string
	}{
		{bucketAccessKey, "S3 access key ID for the video bucket: "},
		{bucketSecretKey, "S3 secret access key for the video bucket: "},
		{openAIKey, "OpenAI API key: "},
	} {
		fmt.Print(ask.prompt)
		typed, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return fmt.Errorf("read %s: %w", ask.secret.Name, err)
		}
		value := strings.TrimSpace(string(typed))
		if value == "" {
			return errors.New(ask.secret.Name + " needs a value")
		}
		if err := ask.secret.Set(ctx, value); err != nil {
			return err
		}
	}
	// LazyCloud creates the signing key with the first callback, but the inbox
	// lists it as a secret, and a deploy that names a missing secret is refused.
	err := lazycloud.Secret{Name: callback.SigningKey}.Create(ctx, "whsec_"+rand.Text())
	if refused, ok := errors.AsType[*lazycloud.APIError](err); err != nil && (!ok || refused.Code != lazycloud.CodeConflict) {
		return err
	}
	fmt.Printf("Stored %s, %s and %s. %s is set.\n", bucketAccessKey.Name, bucketSecretKey.Name, openAIKey.Name, callback.SigningKey)
	return nil
}

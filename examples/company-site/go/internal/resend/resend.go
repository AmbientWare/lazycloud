// Package resend sends the waitlist confirmation email through Resend's HTTP
// API.
package resend

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"time"

	"company-site/internal/waitlist"
)

const (
	emailsURL = "https://api.resend.com/emails"
	company   = "Fernhill"
)

var client = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type email struct {
	From    string   `json:"from"`
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	Text    string   `json:"text"`
	HTML    string   `json:"html"`
}

func confirmation(sender string, signup waitlist.Signup) email {
	const line = "Thanks for joining the " + company + " waitlist. We will write again when your invite is ready."
	const ignore = "If you did not sign up, ignore this email."
	return email{
		From:    sender,
		To:      []string{signup.Email},
		Subject: "You are on the " + company + " waitlist",
		Text:    line + "\n\n" + ignore,
		HTML:    "<p>" + line + "</p><p>" + ignore + "</p>",
	}
}

// SendConfirmation emails the signup from the sender's address.
func SendConfirmation(ctx context.Context, apiKey, sender string, signup waitlist.Signup) error {
	body, err := json.Marshal(confirmation(sender, signup))
	if err != nil {
		return fmt.Errorf("encode the email: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, emailsURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	// Resend sends one email per key for 24 hours, so a retry cannot send a second.
	request.Header.Set("Idempotency-Key", "waitlist-confirmation/"+signup.ID)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("could not reach Resend: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		reason, _ := io.ReadAll(io.LimitReader(response.Body, 300))
		return fmt.Errorf("Resend answered %d: %s", response.StatusCode, reason)
	}
	return nil
}

package delivery

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"weekly-reports/internal/report"
)

const resendURL = "https://api.resend.com/emails"

var client = &http.Client{
	Timeout:       20 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Email sends through Resend.
type Email struct {
	APIKey string
	From   string
	To     []string
	// RunID is the task the email belongs to. Resend sends one email per key
	// for 24 hours, so a retry that follows a lost answer sends no second copy.
	RunID string
}

func (e Email) Send(ctx context.Context, r report.Report) error {
	html, err := r.HTML()
	if err != nil {
		return err
	}
	header := http.Header{
		"Authorization":   {"Bearer " + e.APIKey},
		"Idempotency-Key": {"weekly-report-" + e.RunID},
	}
	return post(ctx, resendURL, header, map[string]any{
		"from":    e.From,
		"to":      e.To,
		"subject": r.Title(),
		"html":    html,
		"text":    r.Text(),
	})
}

// Slack posts to an incoming webhook.
type Slack struct{ WebhookURL string }

func (s Slack) Send(ctx context.Context, r report.Report) error {
	commentary := ""
	if r.Commentary != nil {
		commentary = plain(*r.Commentary) + "\n"
	}
	text := fmt.Sprintf("*%s*\n%s```\n%s\n```", plain(r.Title()), commentary, plain(r.Figures.Text()))
	return post(ctx, s.WebhookURL, http.Header{}, map[string]any{"text": text})
}

// plain keeps product names and commentary from becoming a mention or a link.
var plain = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

func post(ctx context.Context, address string, header http.Header, message any) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address to post to is not a URL")
	}
	request.Header = header
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		// A Slack webhook URL is a credential, and a url.Error quotes it.
		if failed, ok := errors.AsType[*url.Error](err); ok {
			err = failed.Err
		}
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		reason, _ := io.ReadAll(io.LimitReader(response.Body, 200))
		return fmt.Errorf("it answered %d: %s", response.StatusCode, reason)
	}
	return nil
}

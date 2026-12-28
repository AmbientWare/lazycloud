// Package slack posts each decision to a Slack incoming webhook.
package slack

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"purchase-approvals/internal/purchase"
)

var client = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// PostDecision tells the webhook's channel about a decided request.
func PostDecision(ctx context.Context, webhookURL string, request purchase.Request) error {
	body, err := json.Marshal(map[string]string{"text": message(request)})
	if err != nil {
		return fmt.Errorf("encode the message: %w", err)
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("SLACK_WEBHOOK_URL is not a URL")
	}
	post.Header.Set("Content-Type", "application/json")
	response, err := client.Do(post)
	if err != nil {
		// The webhook URL is the credential, and a url.Error quotes it.
		if failed, ok := errors.AsType[*url.Error](err); ok {
			err = failed.Err
		}
		return fmt.Errorf("could not reach Slack: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("Slack answered %d", response.StatusCode)
	}
	return nil
}

func message(request purchase.Request) string {
	decidedBy := "nobody"
	if request.DecidedBy != nil {
		decidedBy = *request.DecidedBy
	}
	return fmt.Sprintf("*%s:* %s for %s\nRequested by %s: %s\nDecided by %s",
		request.Status.Title(), plain(request.Item), purchase.FormatCents(request.AmountCents),
		plain(request.RequestedBy), plain(request.Reason), plain(decidedBy))
}

// plain keeps what people typed from becoming a mention or a link.
var plain = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

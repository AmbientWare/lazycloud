// Package openai asks an OpenAI model through the Responses API.
package openai

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	responsesURL = "https://api.openai.com/v1/responses"
	attempts     = 3
)

var client = &http.Client{Timeout: time.Minute}

type request struct {
	Model        string    `json:"model"`
	Instructions string    `json:"instructions"`
	Input        string    `json:"input"`
	Reasoning    reasoning `json:"reasoning"`
}

type reasoning struct {
	Effort string `json:"effort"`
}

type response struct {
	Output []struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}

// Ask gives the model instructions and an input and returns the text it
// answers with. It tries again when OpenAI is busy or cannot be reached.
func Ask(ctx context.Context, apiKey, model, instructions, input string) (string, error) {
	body, err := json.Marshal(request{
		Model:        model,
		Instructions: instructions,
		Input:        input,
		Reasoning:    reasoning{Effort: "low"},
	})
	if err != nil {
		return "", fmt.Errorf("encode the request to OpenAI: %w", err)
	}
	for attempt := 1; ; attempt++ {
		answer, temporary, err := ask(ctx, apiKey, body)
		if err == nil && answer == "" {
			err = errors.New(model + " returned no answer")
		}
		if err == nil || !temporary || attempt == attempts {
			return answer, err
		}
		select {
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func ask(ctx context.Context, apiKey string, body []byte) (answer string, temporary bool, err error) {
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, responsesURL, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	post.Header.Set("Authorization", "Bearer "+apiKey)
	post.Header.Set("Content-Type", "application/json")
	reply, err := client.Do(post)
	if err != nil {
		return "", true, fmt.Errorf("could not reach OpenAI: %w", err)
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		reason, _ := io.ReadAll(io.LimitReader(reply.Body, 500))
		temporary = reply.StatusCode == http.StatusTooManyRequests || reply.StatusCode >= http.StatusInternalServerError
		return "", temporary, fmt.Errorf("OpenAI answered %d: %s", reply.StatusCode, reason)
	}
	var answered response
	if err := json.UnmarshalRead(reply.Body, &answered); err != nil {
		return "", true, fmt.Errorf("read OpenAI's answer: %w", err)
	}
	var text strings.Builder
	for _, item := range answered.Output {
		for _, part := range item.Content {
			if part.Type == "output_text" {
				text.WriteString(part.Text)
			}
		}
	}
	return strings.TrimSpace(text.String()), false, nil
}

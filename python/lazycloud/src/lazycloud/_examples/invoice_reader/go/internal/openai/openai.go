// Package openai asks an OpenAI model through the Responses API.
package openai

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const responsesURL = "https://api.openai.com/v1/responses"

var client = &http.Client{Timeout: 60 * time.Second}

type request struct {
	Model        string    `json:"model"`
	Instructions string    `json:"instructions"`
	Input        string    `json:"input"`
	Reasoning    reasoning `json:"reasoning"`
	Text         text      `json:"text"`
}

type reasoning struct {
	Effort string `json:"effort"`
}

type text struct {
	Format format `json:"format"`
}

type format struct {
	Type   string         `json:"type"`
	Name   string         `json:"name"`
	Schema jsontext.Value `json:"schema"`
	Strict bool           `json:"strict"`
}

type response struct {
	Output []struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}

// Ask gives the model instructions and an input, and reads its answer, which
// follows the JSON Schema, into a value.
func Ask(ctx context.Context, apiKey, model, instructions, input string, schema jsontext.Value, into any) error {
	body, err := json.Marshal(request{
		Model:        model,
		Instructions: instructions,
		Input:        input,
		Reasoning:    reasoning{Effort: "low"},
		Text:         text{Format: format{Type: "json_schema", Name: "answer", Schema: schema, Strict: true}},
	})
	if err != nil {
		return fmt.Errorf("encode the request to OpenAI: %w", err)
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, responsesURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	post.Header.Set("Authorization", "Bearer "+apiKey)
	post.Header.Set("Content-Type", "application/json")
	reply, err := client.Do(post)
	if err != nil {
		return fmt.Errorf("could not reach OpenAI: %w", err)
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		reason, _ := io.ReadAll(io.LimitReader(reply.Body, 500))
		return fmt.Errorf("OpenAI answered %d: %s", reply.StatusCode, reason)
	}
	var answered response
	if err := json.UnmarshalRead(reply.Body, &answered); err != nil {
		return fmt.Errorf("read OpenAI's answer: %w", err)
	}
	var answer strings.Builder
	for _, item := range answered.Output {
		for _, part := range item.Content {
			if part.Type == "output_text" {
				answer.WriteString(part.Text)
			}
		}
	}
	if answer.Len() == 0 {
		return errors.New(model + " returned no answer")
	}
	// An answer cut off mid-way is not valid JSON.
	if err := json.Unmarshal([]byte(answer.String()), into); err != nil {
		return fmt.Errorf("%s returned an incomplete answer: %w", model, err)
	}
	return nil
}

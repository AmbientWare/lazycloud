// Package webhook is the HTTP route GitHub delivers issue events to.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"coding-agents/internal/issues"
	"coding-agents/internal/settings"
)

const maxDeliveryBytes = 1_000_000

type answer struct {
	Status string  `json:"status"`
	TaskID *string `json:"task_id"`
}

// New builds the app. secret is the webhook secret set in GitHub. start begins
// work on a job and returns its task ID, or an empty one when the issue is
// already being worked on.
func New(secret string, start func(context.Context, issues.Job) (string, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /github", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDeliveryBytes))
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, "delivery too large", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			http.Error(w, "the delivery did not arrive", http.StatusBadRequest)
			return
		}
		if !signed(secret, body, r.Header.Get("X-Hub-Signature-256")) {
			http.Error(w, "signature does not match", http.StatusUnauthorized)
			return
		}
		event := r.Header.Get("X-GitHub-Event")
		if event == "" {
			http.Error(w, "the X-GitHub-Event header is missing", http.StatusUnprocessableEntity)
			return
		}
		if event == "ping" {
			reply(w, answer{Status: "pong"})
			return
		}
		job, asked, err := issueJob(event, body)
		if err != nil {
			http.Error(w, "not an issues event GitHub sends", http.StatusUnprocessableEntity)
			return
		}
		if !asked {
			reply(w, answer{Status: "ignored"})
			return
		}
		task, err := start(r.Context(), job)
		switch {
		case err != nil:
			slog.ErrorContext(r.Context(), "start an issue run", "issue", job.Number, "error", err)
			http.Error(w, "the issue worker is not accepting work; redeliver later", http.StatusServiceUnavailable)
		case task == "":
			reply(w, answer{Status: "already_running"})
		default:
			reply(w, answer{Status: "started", TaskID: &task})
		}
	})
	return mux
}

func reply(w http.ResponseWriter, body answer) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, body) // It fails only when the caller left.
}

// signed is whether X-Hub-Signature-256 is the HMAC of the exact body bytes
// under the secret.
func signed(secret string, body []byte, signature string) bool {
	given, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(given, mac.Sum(nil))
}

type issuesEvent struct {
	Action string `json:"action"`
	Label  struct {
		Name string `json:"name"`
	} `json:"label"`
	Issue struct {
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
	} `json:"issue"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

func (e issuesEvent) complete() bool {
	return e.Action != "" && e.Issue.Number != 0 && e.Issue.Title != "" && e.Repository.FullName != ""
}

// issueJob is the job a delivery asks for. Only one that labels an issue of the
// repository asks for any.
//
// Only people with triage access can label issues, so the label is the approval
// step between an issue anyone can open and an agent that spends money on it.
func issueJob(event string, body []byte) (job issues.Job, asked bool, err error) {
	if event != "issues" {
		return job, false, nil
	}
	var delivery issuesEvent
	if err := json.Unmarshal(body, &delivery); err != nil {
		return job, false, err
	}
	if !delivery.complete() {
		return job, false, errors.New("the event lacks its action, issue or repository")
	}
	if delivery.Action != "labeled" || delivery.Label.Name != settings.TriggerLabel ||
		!strings.EqualFold(delivery.Repository.FullName, settings.Repository) {
		return job, false, nil
	}
	job = issues.Job{
		Repository: delivery.Repository.FullName,
		Number:     delivery.Issue.Number,
		Title:      delivery.Issue.Title,
		Body:       delivery.Issue.Body,
	}
	if text := []rune(job.Body); len(text) > settings.MaxIssueChars {
		job.Body = string(text[:settings.MaxIssueChars]) + "\n\n[The issue continues; it was cut to fit.]"
	}
	return job, true, nil
}

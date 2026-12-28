// Package web is the website: the pages in site/ and the route the waitlist
// form posts to.
package web

import (
	"cmp"
	"context"
	"embed"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"company-site/internal/waitlist"
)

const maxRequestBytes = 4 << 10

//go:embed site
var embedded embed.FS

type joinRequest struct {
	Email string `json:"email"`
}

// New builds the site. queueConfirmation arranges the email to the signup with
// an ID and returns without waiting for it.
func New(signups waitlist.Signups, queueConfirmation func(ctx context.Context, id string) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /waitlist", func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		var request joinRequest
		body := http.MaxBytesReader(w, r.Body, maxRequestBytes)
		if err := json.UnmarshalRead(body, &request, json.RejectUnknownMembers(true)); err != nil {
			refuse(w, http.StatusUnprocessableEntity, "send the email address, and nothing else, as JSON")
			return
		}
		signup, err := waitlist.Join(ctx, signups, request.Email)
		switch {
		case errors.Is(err, waitlist.ErrNotAnAddress):
			refuse(w, http.StatusUnprocessableEntity, err.Error())
			return
		case errors.Is(err, waitlist.ErrFull):
			refuse(w, http.StatusServiceUnavailable, err.Error())
			return
		case err != nil:
			slog.ErrorContext(ctx, "store a signup", "error", err)
			refuse(w, http.StatusInternalServerError, "could not store the signup")
			return
		}
		if signup.ConfirmationSentAt == nil {
			if err := queueConfirmation(ctx, signup.ID); err != nil {
				slog.ErrorContext(ctx, "queue a confirmation", "error", err)
				refuse(w, http.StatusServiceUnavailable, "could not queue the confirmation email")
				return
			}
		}
		writeJSON(w, http.StatusAccepted, joinRequest{Email: signup.Email})
	})
	mux.Handle("GET /", pages())
	return mux
}

func pages() http.Handler {
	// Both names are embedded above, so neither can be missing.
	site, _ := fs.Sub(embedded, "site")
	notFound, _ := fs.ReadFile(site, "404.html")
	files := http.FileServerFS(site)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := fs.Stat(site, cmp.Or(strings.Trim(r.URL.Path, "/"), ".")); err != nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(notFound)
			return
		}
		files.ServeHTTP(w, r)
	})
}

func refuse(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]string{"detail": detail})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, value) // It fails only when the caller left.
}

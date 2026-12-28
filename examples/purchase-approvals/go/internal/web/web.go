// Package web serves the requests page and the JSON routes behind it.
package web

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"purchase-approvals/assets"
	"purchase-approvals/internal/purchase"
)

const maxBodyBytes = 16 << 10

//go:embed pages.html
var pagesHTML string

var pages = template.Must(template.Must(template.New("pages").
	Funcs(template.FuncMap{"cents": purchase.FormatCents}).
	Parse(pagesHTML)).
	ParseFS(assets.Files, "*"))

var refusalStatus = map[purchase.RefusalKind]int{
	purchase.Invalid:         http.StatusUnprocessableEntity,
	purchase.TooLarge:        http.StatusRequestEntityTooLarge,
	purchase.Unknown:         http.StatusNotFound,
	purchase.AlreadyDecided:  http.StatusConflict,
	purchase.LedgerFull:      http.StatusConflict,
	purchase.NoticeNotQueued: http.StatusBadGateway,
}

var outcomes = map[string]purchase.Status{"approve": purchase.Approved, "reject": purchase.Rejected}

type server struct {
	ledger *purchase.Ledger
	notify func(context.Context, purchase.Request) error
}

// New builds the app. notify sends word of a decided request and returns
// without waiting for it to arrive.
func New(ledger *purchase.Ledger, notify func(context.Context, purchase.Request) error) http.Handler {
	s := server{ledger: ledger, notify: notify}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("POST /requests", s.submitForm)
	mux.HandleFunc("POST /requests/{id}/{verdict}", s.decideForm)
	mux.HandleFunc("GET /api/requests", s.list)
	mux.HandleFunc("POST /api/requests", s.submit)
	mux.HandleFunc("POST /api/requests/{id}/{verdict}", s.decide)
	return http.MaxBytesHandler(mux, maxBodyBytes)
}

func (s server) page(w http.ResponseWriter, r *http.Request) {
	requests, err := s.ledger.NewestFirst(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	view := struct {
		Requests []purchase.Request
		Pending  int
	}{Requests: requests}
	for _, request := range requests {
		if request.Status == purchase.Pending {
			view.Pending++
		}
	}
	render(w, r, http.StatusOK, "requests", view)
}

func (s server) submitForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, r, unreadable(err, "the form could not be read"))
		return
	}
	cents, err := purchase.ParseDollars(r.PostFormValue("amount"))
	if err == nil {
		_, err = s.ledger.Submit(r.Context(), purchase.Submission{
			Item:        r.PostFormValue("item"),
			AmountCents: cents,
			Reason:      r.PostFormValue("reason"),
			RequestedBy: r.PostFormValue("name"),
		})
	}
	if err != nil {
		fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s server) decideForm(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, r, unreadable(err, "the form could not be read"))
		return
	}
	if _, err := s.decided(r, r.PostFormValue("name")); err != nil {
		fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s server) list(w http.ResponseWriter, r *http.Request) {
	requests, err := s.ledger.NewestFirst(r.Context())
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, requests)
}

func (s server) submit(w http.ResponseWriter, r *http.Request) {
	var submission purchase.Submission
	err := readJSON(r, &submission)
	if err != nil {
		fail(w, r, err)
		return
	}
	request, err := s.ledger.Submit(r.Context(), submission)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, request)
}

func (s server) decide(w http.ResponseWriter, r *http.Request) {
	var decision struct {
		DecidedBy string `json:"decided_by"`
	}
	if err := readJSON(r, &decision); err != nil {
		fail(w, r, err)
		return
	}
	request, err := s.decided(r, decision.DecidedBy)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, request)
}

func (s server) decided(r *http.Request, by string) (purchase.Request, error) {
	outcome, ok := outcomes[r.PathValue("verdict")]
	if !ok {
		return purchase.Request{}, &purchase.Refusal{Kind: purchase.Unknown, Message: "a request can be approved or rejected"}
	}
	request, err := s.ledger.Decide(r.Context(), r.PathValue("id"), outcome, by)
	if err != nil {
		return purchase.Request{}, err
	}
	if err := s.notify(r.Context(), request); err != nil {
		return purchase.Request{}, &purchase.Refusal{
			Kind:    purchase.NoticeNotQueued,
			Message: fmt.Sprintf("the request is %s, but its Slack message was not queued: %v", request.Status, err),
		}
	}
	return request, nil
}

func fail(w http.ResponseWriter, r *http.Request, err error) {
	status, message := http.StatusInternalServerError, "something went wrong; try again"
	if refusal, ok := errors.AsType[*purchase.Refusal](err); ok {
		status, message = refusalStatus[refusal.Kind], refusal.Message
	} else {
		slog.ErrorContext(r.Context(), "request failed", "path", r.URL.Path, "error", err)
	}
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeJSON(w, status, map[string]string{"detail": message})
		return
	}
	first, size := utf8.DecodeRuneInString(message)
	render(w, r, status, "refusal", string(unicode.ToUpper(first))+message[size:])
}

func render(w http.ResponseWriter, r *http.Request, status int, page string, view any) {
	var body bytes.Buffer
	if err := pages.ExecuteTemplate(&body, page, view); err != nil {
		slog.ErrorContext(r.Context(), "render", "page", page, "error", err)
		http.Error(w, "the page could not be shown", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = body.WriteTo(w)
}

func readJSON(r *http.Request, into any) error {
	err := json.UnmarshalRead(r.Body, into, json.RejectUnknownMembers(true))
	if err == nil {
		return nil
	}
	misfit, ok := errors.AsType[*json.SemanticError](err)
	if !ok {
		return unreadable(err, "the request body is not JSON")
	}
	field := cmp.Or(strings.TrimPrefix(string(misfit.JSONPointer), "/"), "the request body")
	if errors.Is(err, json.ErrUnknownName) {
		return unreadable(err, field+" is not a field of the request")
	}
	return unreadable(err, field+" has a value of the wrong type")
}

func unreadable(err error, reason string) error {
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		return &purchase.Refusal{Kind: purchase.TooLarge, Message: fmt.Sprintf("a request may be at most %d KiB", maxBodyBytes>>10)}
	}
	return &purchase.Refusal{Kind: purchase.Invalid, Message: reason}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, value) // It fails only when the caller left.
}

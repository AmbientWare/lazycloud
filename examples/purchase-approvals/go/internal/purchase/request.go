// Package purchase holds the requests, the rules for deciding one, and money
// as whole cents.
package purchase

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxAmountCents = 100_000_00

// Refusal is an action the app understood and will not carry out.
type Refusal struct {
	Kind    RefusalKind
	Message string
}

type RefusalKind int

const (
	Invalid RefusalKind = iota
	TooLarge
	Unknown
	AlreadyDecided
	LedgerFull
	NoticeNotQueued
)

func (r *Refusal) Error() string { return r.Message }

func refuse(kind RefusalKind, format string, args ...any) error {
	return &Refusal{Kind: kind, Message: fmt.Sprintf(format, args...)}
}

type Status string

const (
	Pending  Status = "pending"
	Approved Status = "approved"
	Rejected Status = "rejected"
)

// Title is the status as the page and Slack show it.
func (s Status) Title() string { return strings.ToUpper(string(s[:1])) + string(s[1:]) }

// Submission is what a person fills in.
type Submission struct {
	Item        string `json:"item"`
	AmountCents int64  `json:"amount_cents"`
	Reason      string `json:"reason"`
	RequestedBy string `json:"requested_by"`
}

// Request is a submission and what became of it.
type Request struct {
	Submission

	ID          string     `json:"id"`
	SubmittedAt time.Time  `json:"submitted_at"`
	Status      Status     `json:"status"`
	DecidedBy   *string    `json:"decided_by"`
	DecidedAt   *time.Time `json:"decided_at"`
}

// checked is the submission with its text trimmed, or why it is refused.
func (s Submission) checked() (Submission, error) {
	var err error
	if s.Item, err = checkedText("item", s.Item, 120); err != nil {
		return s, err
	}
	if s.Reason, err = checkedText("reason", s.Reason, 500); err != nil {
		return s, err
	}
	if s.RequestedBy, err = checkedText("name", s.RequestedBy, 60); err != nil {
		return s, err
	}
	if s.AmountCents <= 0 || s.AmountCents > maxAmountCents {
		return s, refuse(Invalid, "the amount must be above zero and at most %s", FormatCents(maxAmountCents))
	}
	return s, nil
}

func checkedText(name, text string, longest int) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > longest {
		return "", refuse(Invalid, "the %s needs 1 to %d characters", name, longest)
	}
	return text, nil
}

// decide is the decided copy of a pending request.
func (r Request) decide(outcome Status, by string, at time.Time) (Request, error) {
	if r.Status != Pending {
		return r, refuse(AlreadyDecided, "%s already %s this request", *r.DecidedBy, r.Status)
	}
	r.Status, r.DecidedBy, r.DecidedAt = outcome, &by, &at
	return r, nil
}

var dollars = regexp.MustCompile(`^\$?(\d{1,3}(?:,\d{3}){1,2}|\d{1,9})(?:\.(\d{1,2}))?$`)

// ParseDollars reads an amount a person typed, such as 1,249.50 or $40, as
// whole cents.
func ParseDollars(typed string) (int64, error) {
	parts := dollars.FindStringSubmatch(strings.TrimSpace(typed))
	if parts == nil {
		return 0, refuse(Invalid, "write the amount in dollars and cents, such as 1,249.50")
	}
	digits := strings.ReplaceAll(parts[1], ",", "") + (parts[2] + "00")[:2]
	return strconv.ParseInt(digits, 10, 64)
}

// FormatCents writes 124950 as $1,249.50.
func FormatCents(cents int64) string {
	digits := strconv.FormatInt(cents/100, 10)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return fmt.Sprintf("$%s.%02d", digits, cents%100)
}

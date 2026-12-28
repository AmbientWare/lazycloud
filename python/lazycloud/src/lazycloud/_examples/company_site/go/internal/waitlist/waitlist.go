// Package waitlist keeps the signups and decides which email addresses the
// form accepts.
package waitlist

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	lazycloud "github.com/AmbientWare/lazycloud-go"
)

const (
	maxSignups = 5_000
	// maxEmailBytes is the longest address a mail server accepts.
	maxEmailBytes = 254
)

var (
	ErrNotAnAddress = errors.New("enter an email address such as you@example.com")
	ErrFull         = errors.New("the waitlist is full")
)

var emailShape = regexp.MustCompile(`^[^@\s<>,;:"]+@[a-z0-9-]+(\.[a-z0-9-]+)+$`)

// Signup is one person on the waitlist.
type Signup struct {
	ID       string    `json:"id"`
	Email    string    `json:"email"`
	JoinedAt time.Time `json:"joined_at"`
	// ConfirmationSentAt is nil while the email waits.
	ConfirmationSentAt *time.Time `json:"confirmation_sent_at"`
}

// Signups is the map that holds them, by ID.
type Signups = lazycloud.Map[Signup]

// Join stores a signup for the address a visitor typed, or returns the one it
// already has.
func Join(ctx context.Context, signups Signups, typed string) (Signup, error) {
	email := strings.ToLower(strings.TrimSpace(typed))
	if len(email) > maxEmailBytes || !emailShape.MatchString(email) {
		return Signup{}, ErrNotAnAddress
	}
	signup, known, err := signups.Get(ctx, signupID(email))
	if err != nil || known {
		return signup, err
	}
	count, err := signups.Len(ctx)
	if err != nil {
		return Signup{}, err
	}
	if count >= maxSignups {
		return Signup{}, ErrFull
	}
	signup = Signup{ID: signupID(email), Email: email, JoinedAt: time.Now().UTC()}
	return signup, Save(ctx, signups, signup)
}

// Save writes a signup that stays until it is deleted; without the TTL of 0 it
// would expire after seven days.
func Save(ctx context.Context, signups Signups, signup Signup) error {
	return signups.SetTTL(ctx, signup.ID, signup, 0)
}

// List returns every signup, oldest first.
func List(ctx context.Context, signups Signups) ([]Signup, error) {
	var found []Signup
	for id, err := range signups.Keys(ctx) {
		if err != nil {
			return nil, err
		}
		signup, ok, err := signups.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok { // It was not deleted since Keys listed it.
			found = append(found, signup)
		}
	}
	slices.SortFunc(found, func(a, b Signup) int { return a.JoinedAt.Compare(b.JoinedAt) })
	return found, nil
}

// signupID is the same for the same address every time, so joining twice keeps
// one record.
func signupID(email string) string {
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:16])
}

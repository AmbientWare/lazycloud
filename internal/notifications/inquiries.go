package notifications

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

// Anyone can send an enterprise inquiry without an account, so one address
// sends at most InquiriesPerAddressDay a day and everyone together at most
// InquiriesPerHour an hour.
const (
	InquiriesPerAddressDay = 3
	InquiriesPerHour       = 20
)

// SubmitInquiry records an enterprise inquiry and emails it to the
// administrators' address, with replies going to whoever asked. Without an
// address to send it to, it is refused, so nobody waits on an answer.
func (n *Notifications) SubmitInquiry(ctx context.Context, in apitypes.EnterpriseInquiry) error {
	in, err := cleanInquiry(in)
	if err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, n.pool, func(tx pgx.Tx) error {
		q := n.queries.WithTx(tx)
		// The settings row lock serializes inquiries, so concurrent ones
		// count each other.
		settings, err := q.LockAdminAlerts(ctx)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && settings.Email == "" {
			return &apitypes.Error{Code: apitypes.Unavailable, Message: "enterprise inquiries are not open on this deployment"}
		}
		if err != nil {
			return fmt.Errorf("lock admin alerts: %w", err)
		}
		recent, err := q.RecentInquiries(ctx, in.Email)
		if err != nil {
			return fmt.Errorf("count inquiries: %w", err)
		}
		switch {
		case recent.FromAddress >= InquiriesPerAddressDay:
			return &apitypes.Error{Code: apitypes.RateLimited, Message: "we already have your messages and will reply by email"}
		case recent.LastHour >= InquiriesPerHour:
			return &apitypes.Error{Code: apitypes.RateLimited, Message: "too many messages right now; try again in an hour"}
		}
		if err := q.InsertInquiry(ctx, InsertInquiryParams{Name: in.Name, Email: in.Email, Company: in.Company, Message: in.Message}); err != nil {
			return fmt.Errorf("insert inquiry: %w", err)
		}
		return enqueueAlert(ctx, tx, settings.Email, Alert{
			Subject: "Enterprise inquiry from " + in.Company,
			Facts: []Fact{
				{Label: "Name", Value: in.Name},
				{Label: "Email", Value: in.Email},
				{Label: "Company", Value: in.Company},
			},
			Message: in.Message,
			Note:    "Reply to this email to answer " + in.Name + ".",
			ReplyTo: in.Email,
		})
	})
	if err != nil {
		return fmt.Errorf("submit enterprise inquiry: %w", err)
	}
	return nil
}

// cleanInquiry trims each field and puts the name and company, which reach
// the email's subject, on one line.
func cleanInquiry(in apitypes.EnterpriseInquiry) (apitypes.EnterpriseInquiry, error) {
	out := apitypes.EnterpriseInquiry{
		Name:    strings.Join(strings.Fields(in.Name), " "),
		Email:   strings.ToLower(strings.TrimSpace(in.Email)),
		Company: strings.Join(strings.Fields(in.Company), " "),
		Message: strings.TrimSpace(in.Message),
	}
	if out.Name == "" || out.Company == "" || out.Message == "" {
		return out, apitypes.Invalid("name, company and message are required")
	}
	address, err := mail.ParseAddress(out.Email)
	if err != nil || address.Address != out.Email || !strings.Contains(out.Email[strings.LastIndex(out.Email, "@"):], ".") {
		return out, apitypes.Invalid("email must be a single address such as name@example.com")
	}
	return out, nil
}

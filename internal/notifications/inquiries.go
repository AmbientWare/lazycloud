package notifications

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
)

const (
	InquiriesPerAddressDay = 3
	InquiriesPerHour       = 20
)

func (n *Notifications) SubmitInquiry(ctx context.Context, in apitypes.EnterpriseInquiry) error {
	in, err := cleanInquiry(in)
	if err != nil {
		return err
	}
	if err := checkInquiryLimits(ctx, n.queries, in.Email); err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, n.pool, func(tx pgx.Tx) error {
		q := n.queries.WithTx(tx)
		recipient, err := q.LockInquiryRecipient(ctx)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && recipient == "" {
			return &apitypes.Error{Code: apitypes.Unavailable, Message: "enterprise inquiries are not open on this deployment"}
		}
		if err != nil {
			return fmt.Errorf("lock inquiry recipient: %w", err)
		}
		if err := checkInquiryLimits(ctx, q, in.Email); err != nil {
			return err
		}
		if err := q.InsertInquiry(ctx, InsertInquiryParams{Name: in.Name, Email: in.Email, Company: in.Company, Message: in.Message}); err != nil {
			return fmt.Errorf("insert inquiry: %w", err)
		}
		return enqueueAlert(ctx, tx, recipient, Alert{
			Subject: "Enterprise inquiry from " + in.Company,
			Facts: []Fact{
				{Label: "Name", Value: in.Name},
				{Label: "Email", Value: in.Email},
				{Label: "Company", Value: in.Company},
			},
			Message: in.Message,
			Note:    "Reply to this email to answer " + in.Name + ".",
			ReplyTo: &in.Email,
		})
	})
	if err != nil {
		return fmt.Errorf("submit enterprise inquiry: %w", err)
	}
	return nil
}

func checkInquiryLimits(ctx context.Context, q *Queries, address string) error {
	recent, err := q.RecentInquiries(ctx, address)
	if err != nil {
		return fmt.Errorf("count inquiries: %w", err)
	}
	switch {
	case recent.FromAddress >= InquiriesPerAddressDay:
		return &apitypes.Error{Code: apitypes.RateLimited, Message: fmt.Sprintf("one address can send %d messages a day", InquiriesPerAddressDay)}
	case recent.LastHour >= InquiriesPerHour:
		return &apitypes.Error{Code: apitypes.RateLimited, Message: "too many messages right now; try again in an hour"}
	}
	return nil
}

func singleLine(value string) string { return strings.Join(strings.Fields(value), " ") }

func cleanInquiry(in apitypes.EnterpriseInquiry) (apitypes.EnterpriseInquiry, error) {
	email, err := NormalizeAddress(in.Email)
	if err != nil {
		return in, err
	}
	out := apitypes.EnterpriseInquiry{
		Name:    singleLine(in.Name),
		Email:   email,
		Company: singleLine(in.Company),
		Message: strings.TrimSpace(in.Message),
	}
	if out.Name == "" || out.Company == "" || out.Message == "" {
		return out, apitypes.Invalid("name, company and message are required")
	}
	return out, nil
}

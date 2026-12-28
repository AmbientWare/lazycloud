package notifications

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func inquiry(email string) apitypes.EnterpriseInquiry {
	return apitypes.EnterpriseInquiry{Name: "Ada Park", Email: email, Company: "Northwind", Message: "We need 400 GPUs."}
}

func TestInquiryReachesTheAlertAddressAndRepliesGoToItsSender(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	n := NewNotifications(pool, nil, slog.New(slog.DiscardHandler))
	if err := n.SubmitInquiry(t.Context(), inquiry("ada@northwind.example")); apitypes.CodeOf(err) != apitypes.Unavailable {
		t.Fatalf("with nowhere to send it: %v", err)
	}
	if err := n.SetAdminAlerts(t.Context(), apitypes.AdminAlerts{Email: "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	in := inquiry(" Ada@Northwind.example ")
	in.Company, in.Message = "North\r\nwind", "<b>400</b> GPUs"
	if err := n.SubmitInquiry(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	var to, replyTo, subject, html string
	if err := pool.QueryRow(t.Context(), "select recipient, reply_to, subject, html from email_outbox").Scan(&to, &replyTo, &subject, &html); err != nil {
		t.Fatal(err)
	}
	if to != "ops@example.com" || replyTo != "ada@northwind.example" {
		t.Fatalf("sent to %q with replies to %q", to, replyTo)
	}
	if strings.ContainsAny(subject, "\r\n") || strings.Contains(html, "<b>400") {
		t.Fatalf("what the sender typed shaped the email: subject %q, body %s", subject, html)
	}
}

func TestInquiriesAreLimitedPerAddressAndOverall(t *testing.T) {
	t.Parallel()
	pool := dbtest.New(t)
	n := NewNotifications(pool, nil, slog.New(slog.DiscardHandler))
	if err := n.SetAdminAlerts(t.Context(), apitypes.AdminAlerts{Email: "ops@example.com"}); err != nil {
		t.Fatal(err)
	}
	for range InquiriesPerAddressDay - 1 {
		if err := n.SubmitInquiry(t.Context(), inquiry("ada@northwind.example")); err != nil {
			t.Fatal(err)
		}
	}
	inserts, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = inserts.Rollback(context.WithoutCancel(t.Context())) }()
	if _, err := inserts.Exec(t.Context(), "lock table enterprise_inquiries in share mode"); err != nil {
		t.Fatal(err)
	}
	last := make(chan error, 2)
	for range cap(last) {
		go func() { last <- n.SubmitInquiry(t.Context(), inquiry("ada@northwind.example")) }()
	}
	dbtest.WaitForLockWaits(t, pool, cap(last))
	if err := inserts.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if first, second := <-last, <-last; (first == nil) == (second == nil) || apitypes.CodeOf(errors.Join(first, second)) != apitypes.RateLimited {
		t.Fatalf("two at once for an address's last inquiry: %v and %v, want one accepted and one limited", first, second)
	}
	if err := n.SubmitInquiry(t.Context(), inquiry("lin@example.com")); err != nil {
		t.Fatalf("another address: %v", err)
	}
	dbtest.Exec(t, pool, `insert into enterprise_inquiries (name, email, company, message)
		select 'x', 'x' || g || '@example.com', 'x', 'x' from generate_series(1, $1::int) g`, InquiriesPerHour)
	if err := n.SubmitInquiry(t.Context(), inquiry("new@example.com")); apitypes.CodeOf(err) != apitypes.RateLimited {
		t.Fatalf("past the overall limit: %v", err)
	}
}

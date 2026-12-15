package notifications

import (
	"log/slog"
	"strings"
	"sync"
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
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		accepted int
	)
	for range InquiriesPerAddressDay * 3 {
		wg.Go(func() {
			err := n.SubmitInquiry(t.Context(), inquiry("ada@northwind.example"))
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				accepted++
			} else if apitypes.CodeOf(err) != apitypes.RateLimited {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if accepted != InquiriesPerAddressDay {
		t.Fatalf("accepted %d from one address, want %d", accepted, InquiriesPerAddressDay)
	}
	if err := n.SubmitInquiry(t.Context(), inquiry("lin@example.com")); err != nil {
		t.Fatalf("another address: %v", err)
	}
	if _, err := pool.Exec(t.Context(), `insert into enterprise_inquiries (name, email, company, message)
		select 'x', 'x' || g || '@example.com', 'x', 'x' from generate_series(1, $1::int) g`, InquiriesPerHour); err != nil {
		t.Fatal(err)
	}
	if err := n.SubmitInquiry(t.Context(), inquiry("new@example.com")); apitypes.CodeOf(err) != apitypes.RateLimited {
		t.Fatalf("past the overall limit: %v", err)
	}
}

package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/database"
)

// recentCostWindow is how far back the spend beside each account reaches:
// a fixed trailing window, because each account's billing period opens on
// a different day.
const recentCostWindow = 30 * 24 * time.Hour

func recentCostSince() time.Time {
	return time.Now().Add(-recentCostWindow).UTC().Truncate(time.Hour)
}

// AccountFilter narrows the administrator's account list.
type AccountFilter struct {
	Search string
	// Admin selects administrators (true) or other users (false).
	Admin  *bool
	Status *apitypes.UserStatus
	Cursor string
	Limit  int
}

// Accounts lists every user with their billing standing and recent spend,
// for platform administrators. The caller authorizes.
func (b *Billing) Accounts(ctx context.Context, f AccountFilter) (apitypes.BillingAccountAdminPage, error) {
	after := uuid.Nil
	if err := apitypes.DecodeCursor(f.Cursor, &after); err != nil {
		return apitypes.BillingAccountAdminPage{}, err
	}
	pattern := ""
	if f.Search != "" {
		pattern = "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(f.Search) + "%"
	}
	since := recentCostSince()
	size := database.PageSize[int32](f.Limit)
	params := AdminAccountsParams{Since: since, After: after, Pattern: pattern, IsAdmin: f.Admin, RowLimit: size + 1}
	if f.Status != nil {
		status := string(*f.Status)
		params.UserStatus = &status
	}
	rows, err := b.queries.AdminAccounts(ctx, params)
	if err != nil {
		return apitypes.BillingAccountAdminPage{}, fmt.Errorf("list billing accounts: %w", err)
	}
	out := apitypes.BillingAccountAdminPage{Accounts: []apitypes.BillingAccountAdmin{}}
	rows, more := database.Page(rows, size)
	if more {
		out.NextCursor = new(apitypes.EncodeCursor(rows[len(rows)-1].ID))
	}
	for _, row := range rows {
		account, err := adminAccountOut(AdminAccountRow(row), since)
		if err != nil {
			return apitypes.BillingAccountAdminPage{}, err
		}
		out.Accounts = append(out.Accounts, account)
	}
	return out, nil
}

// SetComplimentary waives the user's usage charges from now, or stops
// waiving them. Usage keeps its price either way. The caller authorizes.
func (b *Billing) SetComplimentary(ctx context.Context, user uuid.UUID, complimentary bool) (apitypes.BillingAccountAdmin, error) {
	since := recentCostSince()
	var row AdminAccountRow
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		q := b.queries.WithTx(tx)
		if _, err := q.AccountUser(ctx, user); errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("read user: %w", err)
		}
		if err := ensureAccount(ctx, q, user); err != nil {
			return err
		}
		if _, err := q.SetComplimentary(ctx, SetComplimentaryParams{UserID: user, Complimentary: complimentary}); err != nil {
			return fmt.Errorf("set complimentary: %w", err)
		}
		var err error
		row, err = q.AdminAccount(ctx, AdminAccountParams{ID: user, Since: since})
		return err
	})
	if err != nil {
		return apitypes.BillingAccountAdmin{}, fmt.Errorf("set complimentary: %w", err)
	}
	return adminAccountOut(row, since)
}

func adminAccountOut(row AdminAccountRow, since time.Time) (apitypes.BillingAccountAdmin, error) {
	out := apitypes.BillingAccountAdmin{
		User: apitypes.User{
			Id: row.ID, DisplayName: row.DisplayName, AvatarUrl: row.AvatarUrl, GithubLogin: row.GithubLogin,
			IsAdmin: row.IsAdmin, Status: apitypes.UserStatus(row.UserStatus), CreatedAt: row.CreatedAt,
		},
		PaymentMethodOnFile: row.PaymentMethodAttachedAt != nil,
		ComplimentarySince:  row.ComplimentarySince,
		RecentCostNanos:     row.RecentCostNanos,
		RecentCostSince:     since,
	}
	if row.Email != nil {
		out.User.Email = *row.Email
	}
	if row.TermsVersion != nil {
		plan, err := planOfTerms(TermsVersion(*row.TermsVersion))
		if err != nil {
			return apitypes.BillingAccountAdmin{}, err
		}
		id := apitypes.PlanId(plan.ID)
		out.Plan = &id
	}
	if row.Status != nil {
		status := apitypes.BillingStatus(*row.Status)
		out.Status = &status
	}
	return out, nil
}

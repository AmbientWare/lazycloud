package billing

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
)

func TestUnfundedAccountsAreWarnedAndKeepTheirDataForTheRetentionWindow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	owner := f.user()
	ws := f.workspace(owner)
	idle, database := f.user(), f.user()
	f.workspace(idle)
	f.database(f.workspace(database), 1)
	for _, user := range []uuid.UUID{owner, idle, database} {
		f.account(user)
	}
	dbtest.Exec(t, f.pool, "insert into volumes (workspace_id, name) values ($1, 'data')", ws)
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0")

	sweep := func() RetentionResult {
		t.Helper()
		result, err := f.billing.SweepRetention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	// Only the accounts that store data start a period, once.
	if result := sweep(); result.Started != 2 || dbtest.One[bool](t, f.pool, "select exists (select 1 from unfunded_periods where user_id = $1)", idle) {
		t.Fatalf("started %d periods, want one for the volume's account and one for the database's", result.Started)
	}
	if result := sweep(); result.Started != 0 {
		t.Fatalf("a second sweep started %d periods", result.Started)
	}
	var recipient, state string
	if err := f.pool.QueryRow(t.Context(), `select e.recipient, e.state from unfunded_periods p
		join email_outbox e on e.id = p.message_id where p.user_id = $1`, owner).Scan(&recipient, &state); err != nil {
		t.Fatal(err)
	}
	if recipient != f.email(owner) || state != "queued" {
		t.Fatalf("warning to %q is %s", recipient, state)
	}

	// Credit restored in the window keeps the data and withdraws the
	// unsent warning.
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 1 where user_id = $1", owner)
	if result := sweep(); result.Ended != 1 {
		t.Fatalf("ended %d periods", result.Ended)
	}
	if err := f.pool.QueryRow(t.Context(), "select state from email_outbox where recipient = $1", f.email(owner)).Scan(&state); err != nil || state != "discarded" {
		t.Fatalf("warning after credit returned: %s %v", state, err)
	}

	// Without credit for the whole period, the workspace's data goes.
	dbtest.Exec(t, f.pool, "update credit_lots set spent_nanos = amount_nanos where user_id = $1", owner)
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0 where user_id = $1", owner)
	sweep()
	if expired, err := f.billing.ExpiredUnfunded(t.Context()); err != nil || len(expired) != 0 {
		t.Fatalf("expired before the window: %+v %v", expired, err)
	}
	dbtest.Exec(t, f.pool, "update unfunded_periods set started_at = now() - $1::interval where user_id = $2 and ended_at is null", UnfundedRetention+time.Minute, owner)
	// Credit granted on the last day keeps the data before any rollup has
	// counted it.
	late := f.grant(creditGrant{user: owner, kind: kindPurchased, source: "purchase:late", amount: 5 * NanosPerUSD, effective: f.now()})
	if expired, err := f.billing.ExpiredUnfunded(t.Context()); err != nil || len(expired) != 0 {
		t.Fatalf("expired %+v, %v; credit added on the last day keeps the data", expired, err)
	}
	dbtest.Exec(t, f.pool, "update credit_lots set spent_nanos = amount_nanos where id = $1", late)
	dbtest.Exec(t, f.pool, "update billing_balances set balance_nanos = 0, due = false where user_id = $1", owner)
	expired, err := f.billing.ExpiredUnfunded(t.Context())
	if err != nil || len(expired) != 1 || expired[0].User != owner || len(expired[0].Workspaces) != 1 || expired[0].Workspaces[0] != ws {
		t.Fatalf("expired %+v %v", expired, err)
	}
	if err := f.billing.EndRetention(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	if expired, err := f.billing.ExpiredUnfunded(t.Context()); err != nil || len(expired) != 0 {
		t.Fatalf("after the data is gone: %+v %v", expired, err)
	}
}

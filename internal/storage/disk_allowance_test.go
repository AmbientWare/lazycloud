package storage_test

import (
	"testing"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/billing"
)

func TestDisksAreHeldToThePlansAllowance(t *testing.T) {
	t.Parallel()
	f := newFixture(t, diskSpec)
	container := f.container()
	if _, err := f.pool.Exec(t.Context(), `
with owner as (select user_id from workspace_members where workspace_id = $1 and role = 'owner'),
     account as (update billing_accounts set complimentary_since = null where user_id in (select user_id from owner))
update billing_balances set balance_nanos = 1000000000 where user_id in (select user_id from owner)`, uuid.UUID(f.ws)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.storage.AcquireDisk(t.Context(), f.host, container, "root"); apitypes.CodeOf(err) != apitypes.LimitReached {
		t.Fatalf("disk on Free: %v", err)
	}
	if _, err := f.pool.Exec(t.Context(), `update billing_accounts set terms_version = $2
		where user_id = (select user_id from workspace_members where workspace_id = $1 and role = 'owner')`, uuid.UUID(f.ws), string(billing.TermsTeam)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.storage.AcquireDisk(t.Context(), f.host, container, "root"); err != nil {
		t.Fatalf("disk on Team: %v", err)
	}
}

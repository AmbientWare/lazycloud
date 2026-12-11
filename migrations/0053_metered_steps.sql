-- held is what a source whose billed amount changes in steps held when its
-- cursor was last written: an account's seats, a database volume's bytes, a
-- disk's attached bytes. A pass that reads another amount bills the time up
-- to itself at this one.
alter table usage_cursors add column held bigint;

-- A seat cursor says how many seats its account held, and seats start at the
-- pass that first sees them.
delete from usage_cursors where source_kind = 'seats';

-- Each metering pass zeroes the accounts it metered no container for.
drop index billing_balances_live;
create index billing_balances_live on billing_balances (user_id) where accrued_nanos <> 0 or live_containers > 0;

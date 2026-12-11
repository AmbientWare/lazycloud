-- Each metering pass zeroes the accounts it metered no container for.
drop index billing_balances_live;
create index billing_balances_live on billing_balances (user_id) where accrued_nanos <> 0 or live_containers > 0;

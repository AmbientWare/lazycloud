-- A period's included credit is keyed by its period. Re-key the current
-- period's lot an invoice granted, so the period grant finds it.
update credit_lots l
set source = 'period:' || a.stripe_subscription_id || ':' || floor(extract(epoch from l.effective_at))::bigint
from billing_accounts a
where a.user_id = l.user_id and l.kind = 'subscription' and l.source like 'invoice:%'
  and a.stripe_subscription_id is not null
  and l.effective_at = a.period_started_at and l.expires_at = a.period_ended_at;

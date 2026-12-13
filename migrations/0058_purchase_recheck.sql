alter table credit_purchases alter column next_attempt_at drop not null;
drop index credit_purchases_due;
create index credit_purchases_due on credit_purchases (next_attempt_at) where status in ('pending', 'succeeded');

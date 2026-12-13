alter table unfunded_periods add column ended_at timestamptz;
alter table unfunded_periods drop constraint unfunded_periods_pkey;
alter table unfunded_periods add primary key (user_id, started_at);
alter table unfunded_periods add check (ended_at is null or ended_at >= started_at);
create unique index unfunded_periods_open on unfunded_periods (user_id) where ended_at is null;
drop index unfunded_periods_started;
create index unfunded_periods_started on unfunded_periods (started_at) where ended_at is null;

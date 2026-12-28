alter table hosts add column processor text;
alter table memory_snapshots add column processor text;

drop index memory_snapshots_automatic;
create unique index memory_snapshots_automatic on memory_snapshots (release_id, processor) nulls not distinct
    where automatic and state <> 'failed';

alter table containers drop constraint containers_capacity_wait_check;
alter table containers add constraint containers_capacity_wait_check check (capacity_wait in (
    'provisioning', 'limit', 'batch', 'deferred', 'cooldown', 'quota', 'margin', 'no_offer', 'processor'
));

-- size_checked_at is when storage last tried to measure a volume, and
-- size_measured_at when it last could. Volumes are measured in the order of
-- the try, so one that cannot be measured does not hold the others back.
alter table volumes add column size_checked_at timestamptz;
update volumes set size_checked_at = size_measured_at;
drop index volumes_measured;
create index volumes_measured on volumes (size_checked_at nulls first) where state = 'active';

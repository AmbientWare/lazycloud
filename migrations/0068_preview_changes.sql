-- The files that differ from the preview's source, as a source archive: what a
-- preview is to run, and what its host last said each container holds.
alter table previews add column changes_sha256 bytea check (length(changes_sha256) = 32);
alter table containers add column changes_sha256 bytea check (length(changes_sha256) = 32);

-- A release that gave up starts no container until a user acts on it.
create function gave_up(r releases, start_failure_limit integer) returns boolean
language sql immutable
return r.load_error is not null or r.start_failures >= start_failure_limit;

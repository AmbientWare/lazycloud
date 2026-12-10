-- spot_held_at is when compute first held room for the container on a
-- serving Spot host. Room a container does not move into is released after
-- a bounded wait, and held again only after a backoff from this instant.
alter table containers add column spot_held_at timestamptz;

-- The lead: the one edge that keeps every release's waiting line and counts
-- the requests each container serves, so a container's concurrency and
-- max_pending_tasks hold however many edges take traffic. The other edges
-- take each request's slot from it over its relay. An edge claims the lead
-- when there is none and takes it from a lead whose relay does not answer;
-- the row goes with the lead's registration.
create table edge_lead (
    sole boolean primary key default true check (sole),
    edge_id uuid not null references edges (id) on delete cascade
);

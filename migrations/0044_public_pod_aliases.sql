alter table pod_addresses add column public_id uuid;

create unique index pod_addresses_public on pod_addresses (public_id) where public_id is not null;

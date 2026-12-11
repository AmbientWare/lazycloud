-- Whether the host's agent answers a held request before its body is sent.
-- An edge relaying to the host holds a body only then. An edge from before
-- this column writes links without it, so a link it creates says false.
alter table host_data_links add column admits boolean not null default false;

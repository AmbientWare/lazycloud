-- A host whose traffic program is being replaced listens at two edges at once.
alter table host_data_links drop constraint host_data_links_pkey;
alter table host_data_links add primary key (host_id, edge_id);
alter table host_data_links rename column updated_at to linked_at;

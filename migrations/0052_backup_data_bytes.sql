alter table block_volume_snapshots add column data_bytes bigint check (data_bytes >= 0);

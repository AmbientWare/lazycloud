alter table ledger_entries add column database_id uuid;

update ledger_entries e
set database_id = coalesce(n.replica_of, n.id)
from databases n
where n.workload_id = e.workload_id;

insert into billed_names (id, name, workload_kind)
select d.id, d.name, null
from databases d
where exists (select 1 from ledger_entries e where e.database_id = d.id)
on conflict (id) do nothing;

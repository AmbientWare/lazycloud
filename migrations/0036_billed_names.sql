-- What the ledger billed outlives its row here: a workspace, app, workload,
-- disk or volume by its name, an image build by its image's id. kind is a
-- workload's. Metering writes a row with the entries it explains.
create table billed_names (
    id uuid primary key,
    name text not null,
    kind text
);

insert into billed_names (id, name, kind)
select id, name, null from workspaces
union all select id, name, null from apps
union all select id, name, kind from workloads
union all select id, name, null from disks
union all select id, name, null from volumes;

alter table ledger_entries
    add column image_build_id uuid check (image_build_id is null or category = 'image-build');

update ledger_entries e set image_build_id = c.image_build_id
from containers c
where e.source_kind = 'container' and e.category = 'image-build' and c.id = e.source_id;

insert into billed_names (id, name)
select b.id, i.id from image_builds b
join images i on i.digest = b.image_digest
where b.id in (select image_build_id from ledger_entries where image_build_id is not null);

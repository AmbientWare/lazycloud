-- A rebuild changes the default for new releases. Older releases still
-- need the digest they pinned until the workspace drops the image.
create table workspace_image_revisions (
    workspace_id uuid not null,
    image_digest bytea not null,
    reference text not null,
    primary key (workspace_id, image_digest, reference),
    foreign key (workspace_id, image_digest) references workspace_images on delete cascade
);

insert into workspace_image_revisions (workspace_id, image_digest, reference)
select distinct w.workspace_id, w.image_digest, r.spec -> 'image' ->> 'reference'
from workspace_images w
join images i on i.digest = w.image_digest
join apps a on a.workspace_id = w.workspace_id
join workloads l on l.app_id = a.id
join releases r on r.workload_id = l.id and r.spec -> 'image' ->> 'image_id' = i.id
where split_part(r.spec -> 'image' ->> 'reference', '@', 1) = split_part(w.reference, '@', 1)
  and r.spec -> 'image' ->> 'reference' <> w.reference;

create function hold_workspace_image(ws uuid, requested text, pinned text) returns boolean
language sql volatile
return requested is null or exists (
    select 1 from workspace_images w join images i on i.digest = w.image_digest
    where w.workspace_id = ws and i.id = requested
      and (pinned is null or pinned = w.reference or pinned = i.reference or exists (
          select 1 from workspace_image_revisions v
          where v.workspace_id = ws and v.image_digest = w.image_digest and v.reference = pinned
      ))
    for share of w
);

create or replace view held_releases as
select id, null::uuid as snapshot_id from live_releases
union all
select s.release_id, s.id from memory_snapshots s
join releases r on r.id = s.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where s.state in ('pending', 'available') and not s.automatic and w.desired_state <> 'deleted' and a.state <> 'deleted';

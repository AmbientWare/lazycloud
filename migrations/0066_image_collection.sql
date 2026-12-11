-- The releases that keep an image in use: one that can still start
-- containers, and one a sandbox can be restored into from a memory snapshot
-- while its workload and app are not deleted. snapshot_id is that snapshot.
create view held_releases as
select id, null::uuid as snapshot_id from live_releases
union all
select s.release_id, s.id from memory_snapshots s
join releases r on r.id = s.release_id
join workloads w on w.id = r.workload_id
join apps a on a.id = w.app_id
where s.state = 'available' and not s.automatic and w.desired_state <> 'deleted' and a.state <> 'deleted';

-- The images somebody holds: a workspace resolved it and has not deleted
-- it, a build of it runs, a held release pins it, or something live runs
-- its shared copy.
create view held_images as
select image_digest as digest from workspace_images
union
select image_digest from image_builds where state = 'building'
union
select i.digest from images i
join releases r on r.spec -> 'image' ->> 'image_id' = i.id
join held_releases h on h.id = r.id
union
select i.digest from images i join live_image_references l on l.reference = i.reference;

-- When the layer sweep first saw a published image unheld: outside
-- held_images, with its shared copy not published or started within the
-- grace period. The sweep clears it once the image is held again, and takes
-- the shared copy from an image that stays unheld through a grace period:
-- reference goes null, so the image builds again when next resolved, and
-- the copy is queued in image_reference_deletions.
alter table images add column unheld_since timestamptz check (unheld_since is null or reference is not null);

create index images_unheld on images (unheld_since) where unheld_since is not null;

-- image_reference_deletions also takes a repository, a reference with no
-- digest: the sweep deletes everything the registry stores in it. A deleted
-- workspace's repositories are queued that way.

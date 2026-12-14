create or replace view live_releases as
select w.active_release_id as id from workloads w
join apps a on a.id = w.app_id
where w.desired_state <> 'deleted' and a.state <> 'deleted' and w.active_release_id is not null
union
select p.release_id from previews p where preview_live(p)
union
select release_id from containers where state <> 'stopped' and release_id is not null
union
select release_id from tasks where status in ('queued', 'running');

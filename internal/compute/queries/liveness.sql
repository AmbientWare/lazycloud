-- name: StaleHosts :many
select id, last_seen_at
from hosts
where state = 'online'
  and last_seen_at < now() - make_interval(secs => case when database_id is null then @timeout_seconds::float8 else @database_timeout_seconds::float8 end)
  and (updating_until is null or updating_until < now())
  and not (phase = 'resuming' or phase in ('stopping', 'stopped') and reserve_mode is not null)
  and exists (
      select 1 from server_heartbeats s
      where s.seen_at > now() - make_interval(secs => @heartbeat_seconds::float8)
        and s.serving_since < now() - make_interval(secs => @serving_seconds::float8)
  )
  and (last_seen_at, id) > (@after_seen_at::timestamptz, @after_id::uuid)
order by last_seen_at, id
limit @batch_size;

-- name: MarkHostLost :execrows
update hosts
set state = 'lost'
where id = @id
  and state = 'online'
  and last_seen_at < now() - make_interval(secs => case when database_id is null then @timeout_seconds::float8 else @database_timeout_seconds::float8 end)
  and (updating_until is null or updating_until < now())
  and not (phase = 'resuming' or phase in ('stopping', 'stopped') and reserve_mode is not null)
  and exists (
      select 1 from server_heartbeats s
      where s.seen_at > now() - make_interval(secs => @heartbeat_seconds::float8)
        and s.serving_since < now() - make_interval(secs => @serving_seconds::float8)
  );

-- name: BeatServer :exec
with expired as (
    delete from server_heartbeats where seen_at < now() - interval '1 day'
)
insert into server_heartbeats (server_id, serving_since, seen_at)
values (@server_id, now(), now())
on conflict (server_id) do update
set seen_at = now(),
    serving_since = case
        when server_heartbeats.seen_at > now() - make_interval(secs => @fresh_seconds::float8) then server_heartbeats.serving_since
        else now()
    end;

-- name: DeleteServerHeartbeat :exec
delete from server_heartbeats where server_id = @server_id;

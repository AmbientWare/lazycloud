-- name: ConnectionOfAccount :one
select * from cloud_connections where account_id = @account_id;

-- name: LockConnectionOfAccount :one
select * from cloud_connections where account_id = @account_id for update;

-- name: LockConnection :one
select * from cloud_connections where id = @id for update;

-- name: ConnectionAuthorizations :many
select * from cloud_authorizations where connection_id = @connection_id and slot is not null order by generation;

-- name: InsertConnection :one
insert into cloud_connections (account_id, aws_account_id, phase, next_step_at)
values (@account_id, @aws_account_id, 'awaiting_authorization', now())
returning *;

-- name: InsertAuthorization :one
insert into cloud_authorizations (connection_id, generation, mode, slot, phase, role_arn, external_id, region,
                                  stack_name, template_version, template_sha256, node_role_arn,
                                  node_instance_profile, expires_at, setup_step, capabilities)
values (@connection_id, @generation, @mode, 'pending', 'awaiting_authorization', @role_arn, @external_id, @region,
        sqlc.narg(stack_name), sqlc.narg(template_version), sqlc.narg(template_sha256), sqlc.narg(node_role_arn),
        sqlc.narg(node_instance_profile), now() + interval '1 day',
        case when @mode::text = 'managed_stack' then 'waiting_for_stack' end, @capabilities::text[])
returning *;

-- name: NextGeneration :one
select coalesce(max(generation), 0)::int + 1 from cloud_authorizations where connection_id = @connection_id;

-- name: SetConnectionPhase :one
update cloud_connections
set phase = @phase, revision = revision + 1,
    next_step_at = now() + make_interval(secs => sqlc.narg(step_delay_seconds)::float8),
    step_attempts = @step_attempts, action_url = sqlc.narg(action_url), action_label = sqlc.narg(action_label),
    waits_in = sqlc.narg(waits_in), updated_at = now()
where id = @id
returning *;

-- name: SetAuthorizationPhase :exec
update cloud_authorizations
set phase = @phase, slot = sqlc.narg(slot), updated_at = now()
where id = @id;

-- name: StartValidation :exec
update cloud_authorizations
set phase = case when slot = 'active' then phase else 'validating' end, last_validation_started_at = now(), updated_at = now()
where id = @id;

-- name: AuthorizationValidated :exec
update cloud_authorizations
set phase = 'ready', error_code = null, error_message = null, setup_step = null, last_validated_at = now(),
    stack_id = coalesce(sqlc.narg(stack_id), stack_id),
    node_role_arn = coalesce(sqlc.narg(node_role_arn), node_role_arn),
    node_instance_profile = coalesce(sqlc.narg(node_instance_profile), node_instance_profile),
    expires_at = null, updated_at = now()
where id = @id;

-- name: AuthorizationFailed :exec
update cloud_authorizations
set phase = 'degraded', error_code = @error_code, error_message = @error_message,
    setup_step = coalesce(sqlc.narg(setup_step), setup_step), updated_at = now()
where id = @id;

-- name: DeleteConnection :exec
with markets as (
    delete from fleet_markets where starts_with(market, sqlc.arg(id)::uuid::text || '/')
), cooldowns as (
    delete from capacity_cooldowns where connection_key = sqlc.arg(id)::uuid::text
), quotas as (
    delete from fleet_quotas where owner = sqlc.arg(id)::uuid::text
), networks as (
    delete from fleet_networks where owner = sqlc.arg(id)::uuid::text
)
delete from cloud_connections where id = sqlc.arg(id)::uuid;

-- name: ConnectionWorkspaces :many
select name from workspaces where connection_id = @connection_id order by name limit 20;

-- name: ConnectionLiveHosts :one
select count(*)::int from hosts
where connection_id = @connection_id and kind = 'connection' and phase not in ('deleted', 'failed');

-- name: ClaimDueConnection :one
update cloud_connections set next_step_at = now() + make_interval(secs => @lease_seconds::float8)
where id = (
    select id from cloud_connections where next_step_at <= now()
    order by next_step_at, id limit 1
    for update skip locked
)
returning id;

-- name: RoleBoundElsewhere :one
select exists (
    select 1 from cloud_authorizations a
    where a.role_arn = @role_arn and a.slot is not null and a.connection_id is distinct from sqlc.narg(connection_id)::uuid
)::bool;

-- name: AuthorizationLiveHosts :one
select count(*)::int from hosts
where authorization_id = @authorization_id and phase not in ('deleted', 'failed');

-- name: DrainAuthorizationHosts :many
with ended as (
    update hosts h
    set phase = 'terminating', phase_message = 'Shutting down', phase_at = now(), state = 'retired', token_hash = null,
        updated_at = now()
    where h.authorization_id = sqlc.narg(authorization_id)::uuid and h.phase in ('preparing', 'stopping', 'stopped', 'resuming')
    returning h.id
), drained as (
    update hosts h
    set phase = 'draining', capacity_state = 'draining', capacity_reason = 'authorization replaced',
        phase_message = 'Draining; no new work is placed here', phase_at = now(), updated_at = now()
    where h.authorization_id = sqlc.narg(authorization_id)::uuid and h.phase in ('ready', 'joining')
    returning h.id
)
select id from ended union all select id from drained;

-- name: ConnectionAccess :one
select cc.aws_account_id, a.id as authorization_id, a.region, a.role_arn, a.external_id, a.phase, a.error_code, a.error_message, a.capabilities
from cloud_connections cc
join cloud_authorizations a on a.connection_id = cc.id and a.slot = 'active'
where cc.id = @id;

-- name: CheckConnectionNow :exec
update cloud_connections set next_step_at = now()
where id = @id and phase = 'ready' and next_step_at is null;

-- name: RemainingStacks :many
select id, region, stack_name::text as stack_name, stack_id, role_arn, external_id, template_version from cloud_authorizations
where connection_id = @connection_id and mode = 'managed_stack' and stack_name is not null and stack_deleted_at is null
order by generation;

-- name: StackDeleted :exec
update cloud_authorizations set stack_deleted_at = now(), updated_at = now() where id = @id;

-- name: ConnectionRegions :many
select h.region::text from hosts h where h.connection_id = sqlc.arg(connection)::uuid and h.region <> ''
union
select n.region from fleet_networks n where n.owner = sqlc.arg(connection)::uuid::text
order by 1;

-- name: ConnectionHostsAmong :many
select id from hosts where id = any(@ids::uuid[]) and connection_id = @connection_id;

-- name: LiveConnectionInstances :many
select instance_id::text as instance_id, region from hosts
where connection_id = @connection_id and phase not in ('deleted', 'failed') and instance_id is not null
order by instance_id;

-- name: AbandonConnectionHosts :exec
update hosts
set phase = 'failed', state = 'retired', token_hash = null, failure = 'unknown', launch_lease_until = null,
    phase_message = 'Left in the AWS account when its connection was forgotten', phase_at = now(), updated_at = now()
where connection_id = @connection_id and phase not in ('deleted', 'failed');

-- name: OtherConnectionsOfAWSAccount :many
select cc.phase, a.phase as authorization_phase
from cloud_connections cc
join cloud_authorizations a on a.connection_id = cc.id and a.slot = 'active'
where cc.aws_account_id = @aws_account_id and cc.id <> @id;

-- name: LockWorkspaceConnection :one
-- The connection's phase holds until the caller's transaction commits.
select * from cloud_connections where account_id = @account_id for share;

-- name: StackDeleteRequested :exec
update cloud_authorizations
set stack_delete_requested_at = now(), stack_id = coalesce(nullif(@stack_id::text, ''), stack_id), updated_at = now()
where id = @id;

-- name: RequestRemoval :exec
update cloud_connections set removal_requested_at = now() where id = @id;

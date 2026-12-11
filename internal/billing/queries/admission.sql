-- name: WorkspaceOwner :one
select user_id from workspace_members where workspace_id = @workspace_id and role = 'owner';

-- name: WorkspaceTerms :many
-- Every owned workspace with the terms its owner's account is on; an owner
-- with no account has none.
select m.workspace_id, coalesce(a.terms_version, '')::text as terms_version,
       (a.payment_method_attached_at is not null)::bool as has_card,
       (a.complimentary_since is not null)::bool as complimentary
from workspace_members m
left join billing_accounts a on a.user_id = m.user_id
where m.role = 'owner';

-- name: AdmissionWorkspace :one
-- The workspace's owner, and whether it lives in a connected account, whose
-- capacity serves its containers instead of the platform fleet.
select m.user_id, (w.connection_id is not null)::bool as connected
from workspace_members m
join workspaces w on w.id = m.workspace_id
where m.workspace_id = @workspace_id and m.role = 'owner';

-- name: AccountStanding :one
select a.terms_version, a.scheduled_terms_version, a.status, a.payment_method_attached_at, a.complimentary_since,
       a.monthly_usage_limit_nanos, b.balance_nanos, b.accrued_nanos, b.month_spent_nanos, b.month_started_at,
       exists (select 1 from plan_changes p where p.user_id = a.user_id and p.state = 'open')::bool as plan_change_pending,
       now()::timestamptz as now
from billing_accounts a
join billing_balances b on b.user_id = a.user_id
where a.user_id = @user_id;

-- name: LockAccountPlanLimitedAdditions :exec
select pg_advisory_xact_lock(hashtextextended('billing-account:' || cast(@user_id::uuid as text), 0));

-- name: OwnerLiveContainers :one
-- The account's two concurrency pools: containers without GPUs, and the
-- cards the others hold. A mirror build's container is the platform's.
select count(*) filter (where c.gpu_count = 0)::int as cpu_containers,
       coalesce(sum(c.gpu_count), 0)::int as gpus
from workspace_members o
join containers c on c.workspace_id = o.workspace_id
left join image_builds b on b.id = c.image_build_id
where o.user_id = @user_id and o.role = 'owner' and c.state <> 'stopped' and b.mirror is not true;

-- name: OwnedWorkspaceCount :one
-- A workspace being deleted is no longer one the account owns.
select count(*)::int
from workspace_members m
join workspaces w on w.id = m.workspace_id
where m.user_id = @user_id and m.role = 'owner' and w.state = 'active';

-- name: ConnectedCloudCount :one
-- The cloud accounts the account has connected, set up or not.
select count(*)::int from cloud_connections where account_id = @user_id;

-- name: OwnerMemberCount :one
-- Distinct people across the workspaces the account owns, the owner
-- included.
select count(distinct m.user_id)::int
from workspace_members o
join workspace_members m on m.workspace_id = o.workspace_id
where o.user_id = @user_id and o.role = 'owner';

-- name: OwnerHasMember :one
select exists (
    select 1
    from workspace_members o
    join workspace_members m on m.workspace_id = o.workspace_id
    where o.user_id = @owner_id and o.role = 'owner' and m.user_id = @member_id
)::bool;

-- name: OwnerHasMemberEmail :one
select exists (
    select 1
    from workspace_members o
    join workspace_members m on m.workspace_id = o.workspace_id
    join users u on u.id = m.user_id
    where o.user_id = @owner_id and o.role = 'owner' and lower(u.email) = @email::text
)::bool;

-- name: OwnerOpenInvitations :one
-- Open offers to people who are not members yet hold a seat each, so
-- accepting them cannot pass the plan.
select count(distinct i.email)::int
from workspace_members o
join invitations i on i.workspace_id = o.workspace_id
where o.user_id = @owner_id and o.role = 'owner' and i.expires_at > now()
  and not exists (
      select 1
      from workspace_members o2
      join workspace_members m on m.workspace_id = o2.workspace_id
      join users u on u.id = m.user_id
      where o2.user_id = @owner_id and o2.role = 'owner' and lower(u.email) = i.email
  );

-- name: WorkspaceDeclaredStorage :one
select (select coalesce(sum(k.size_bytes), 0) from disks k
        where k.workspace_id = @workspace_id and k.state = 'active')::bigint as disk_bytes,
       (select coalesce(sum(v.target_gib::bigint * 1073741824), 0)
        from block_volumes v
        left join databases d on d.block_volume_id = v.id
        where v.workspace_id = @workspace_id and v.delete_requested_at is null
          and (sqlc.narg(except_database)::uuid is null
               or coalesce(d.replica_of, d.id) is distinct from sqlc.narg(except_database)::uuid))::bigint as volume_bytes;

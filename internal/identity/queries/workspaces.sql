-- name: MemberWorkspaces :many
-- The user's workspaces by name with its role, only restrict_to when set.
select w.id, w.name, w.state, w.created_at, m.role
from workspaces w
join workspace_members m on m.workspace_id = w.id and m.user_id = @user_id
where sqlc.narg(restrict_to)::uuid is null or w.id = sqlc.narg(restrict_to)::uuid
order by w.name
limit @row_limit;

-- name: RenameWorkspace :one
update workspaces set name = @name, updated_at = now()
where id = @id and state = 'active'
returning id, name, state, created_at;

-- name: LockWorkspacesForDeletion :exec
-- Serializes deletions so the last active workspace cannot be deleted by two
-- concurrent requests that each see the other's target still active.
select pg_advisory_xact_lock(hashtextextended('workspace-deletion', 0));

-- name: LockWorkspace :one
select id, name, state, created_at from workspaces where id = @id for update;

-- name: OwnerKeepsAnotherWorkspace :one
-- Whether the workspace's owner owns another active workspace.
select not exists (
    select 1 from workspace_members o
    where o.workspace_id = @id and o.role = 'owner'
      and not exists (
          select 1 from workspace_members m
          join workspaces w on w.id = m.workspace_id
          where m.user_id = o.user_id and m.role = 'owner' and w.state = 'active' and w.id <> @id));

-- name: MarkWorkspaceDeleting :one
update workspaces set state = 'deleting', deletion_requested_at = now(), updated_at = now()
where id = @id
returning id, name, state, created_at;

-- name: DeleteWorkspaceInvitations :many
delete from invitations where workspace_id = @workspace_id returning message_id;

-- name: DeletingWorkspaces :many
select id, name, deletion_requested_at::timestamptz as deletion_requested_at
from workspaces
where state = 'deleting'
order by deletion_requested_at, id
limit @row_limit;

-- name: LockDeletingWorkspace :one
-- Waits for transactions inserting rows that reference the workspace, and
-- holds off new ones, so DeleteDeletingWorkspace sees every container.
select id from workspaces where id = @id and state = 'deleting' for update;

-- name: DeleteDeletingWorkspace :execrows
-- Runs after LockDeletingWorkspace in the same transaction; its own
-- snapshot sees containers committed while the lock was awaited.
delete from workspaces w
where w.id = @id and w.state = 'deleting'
  and not exists (select 1 from containers c where c.workspace_id = w.id and c.state <> 'stopped');

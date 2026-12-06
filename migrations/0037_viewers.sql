alter table workspace_members
    drop constraint workspace_members_role_check,
    add constraint workspace_members_role_check check (role in ('owner', 'administrator', 'member', 'viewer'));

alter table invitations
    drop constraint invitations_role_check,
    add constraint invitations_role_check check (role in ('administrator', 'member', 'viewer'));

create table app_viewers (
    workspace_id uuid not null,
    user_id uuid not null,
    app_id uuid not null references apps (id) on delete cascade,
    primary key (workspace_id, user_id, app_id),
    foreign key (workspace_id, user_id) references workspace_members (workspace_id, user_id) on delete cascade
);

create index app_viewers_app on app_viewers (app_id);

create function viewer_apps(member_workspace uuid, member_user uuid) returns text[]
language sql stable
return array(
    select a.name
    from app_viewers v
    join apps a on a.id = v.app_id
    where v.workspace_id = member_workspace and v.user_id = member_user and a.state <> 'deleted'
    order by a.name
);

create table invitation_apps (
    invitation_id uuid not null references invitations (id) on delete cascade,
    app_id uuid not null references apps (id) on delete cascade,
    primary key (invitation_id, app_id)
);

create index invitation_apps_app on invitation_apps (app_id);

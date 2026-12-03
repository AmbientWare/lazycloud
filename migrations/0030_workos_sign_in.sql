alter table users add column workos_user_id text unique;
alter table users drop column github_user_id, drop column github_login;
create unique index users_email_lower on users (lower(email));

create table enterprise_inquiries (
    id uuid primary key default uuidv7(),
    name text not null,
    email text not null,
    company text not null,
    message text not null,
    created_at timestamptz not null default now()
);
create index enterprise_inquiries_created on enterprise_inquiries (created_at);

alter table email_outbox add column reply_to text;

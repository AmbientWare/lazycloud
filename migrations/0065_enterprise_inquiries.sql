-- What a visitor asks about an enterprise plan. The row keeps the lead when
-- its email fails or is purged, and counts against the limits on sending.
create table enterprise_inquiries (
    id uuid primary key default uuidv7(),
    name text not null,
    email text not null,
    company text not null,
    message text not null,
    created_at timestamptz not null default now()
);
create index enterprise_inquiries_created on enterprise_inquiries (created_at);

-- Where replies to a message go; empty leaves them to the sender address.
alter table email_outbox add column reply_to text not null default '';

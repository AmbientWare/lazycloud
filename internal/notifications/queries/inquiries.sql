-- name: LockInquiryRecipient :one
-- Concurrent inquiries wait here, so each counts the ones before it.
select email from admin_alerts for update;

-- name: RecentInquiries :one
select count(*) filter (where created_at > now() - interval '1 hour') as last_hour,
       count(*) filter (where email = @email) as from_address
from enterprise_inquiries
where created_at > now() - interval '1 day';

-- name: InsertInquiry :exec
insert into enterprise_inquiries (name, email, company, message)
values (@name, @email, @company, @message);

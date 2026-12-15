-- name: RecentInquiries :one
select count(*) filter (where created_at > now() - interval '1 hour') as last_hour,
       count(*) filter (where email = @email) as from_address
from enterprise_inquiries
where created_at > now() - interval '1 day';

-- name: InsertInquiry :exec
insert into enterprise_inquiries (name, email, company, message)
values (@name, @email, @company, @message);

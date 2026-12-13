-- A release is a preview when a previews row names it; previews have no version.
create function is_preview(r releases) returns boolean
language sql stable
return exists (select 1 from previews p where p.release_id = r.id);

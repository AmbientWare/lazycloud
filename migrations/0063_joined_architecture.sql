-- The architecture a host's agent reported when it joined, and '' for a host
-- that has not joined, whose architecture column still holds its default.
create function joined_architecture(h hosts) returns text
language sql stable parallel safe
return case when h.token_hash is not null then h.architecture else '' end;

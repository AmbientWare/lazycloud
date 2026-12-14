alter table cloud_connections add column waits_in text check (waits_in in (
    'retiring_authorization', 'disconnect_draining', 'revoking', 'verifying_revocation'
));

update cloud_connections c
set waits_in = case
        when exists (select 1 from cloud_authorizations a where a.connection_id = c.id and a.slot = 'retiring')
            then 'retiring_authorization'
        else 'disconnect_draining'
    end,
    next_step_at = now()
where phase = 'action_required';

alter table cloud_connections add constraint cloud_connections_waits_in
    check ((phase = 'action_required') = (waits_in is not null));

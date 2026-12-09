alter table block_volumes
    drop constraint block_volumes_state_check,
    drop constraint block_volumes_check3,
    drop constraint block_volumes_check4,
    add constraint block_volumes_state_check check (state in (
        'pending', 'creating', 'available', 'attaching', 'attached', 'released', 'detaching', 'deleting', 'lost'
    )),
    add constraint block_volumes_attach_host_check
        check ((attach_host_id is not null) = (state in ('attaching', 'attached', 'released', 'detaching'))),
    add constraint block_volumes_holder_check
        check (holder_container_id is null or state in ('attached', 'released', 'detaching')),
    add column detach_at timestamptz,
    add constraint block_volumes_detach_check check ((state = 'detaching') = (detach_at is not null));

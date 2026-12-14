-- The secrets a workspace's image was built with, which its layers may hold;
-- empty for no image.
create function image_build_secrets(workspace uuid, image text) returns text[]
language sql stable
return array(
    select jsonb_object_keys(i.build_secrets)
    from images i
    join workspace_images w on w.image_digest = i.digest
    where w.workspace_id = workspace and i.id = image
);

update releases set version = null where version < 0;

alter table releases add constraint releases_version_positive check (version > 0);

drop sequence preview_versions;

-- Each database's engine runs as a uid no other database shares and no
-- image assigns; a uid is never handed out twice.
create sequence database_engine_uids as integer minvalue 1048577 maxvalue 2097151;

alter table databases add column engine_uid integer unique default nextval('database_engine_uids');

alter sequence database_engine_uids owned by databases.engine_uid;

update databases set engine_uid = null where replica_of is not null;

alter table databases add constraint databases_engine_uid_check check ((replica_of is null) = (engine_uid is not null));

lock table api_tokens in access exclusive mode;

delete from api_tokens where connector_id is not null;

drop index api_tokens_connector;

alter table api_tokens drop column connector_id;

drop table connector_codes;

drop table connector_workspaces;

drop table connector_retired_tokens;

drop table connectors;

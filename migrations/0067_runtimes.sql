update releases set spec = spec || '{"runtime": "python"}' where spec ? 'handler';

update releases set spec = spec #- '{image,python_version}' where spec -> 'pod' ? 'database';

alter table images alter column python_version drop not null;

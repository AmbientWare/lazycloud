-- A database node bills at its own rate class: database for the primary and
-- database_standby for the standby. The checks are added unvalidated, which
-- reads no row under the lock that blocks every reader and writer. The next
-- migration validates them.
alter table containers
    drop constraint containers_rate_class_check,
    add constraint containers_rate_class_check
        check (rate_class in ('auto', 'pinned', 'non_preemptible', 'pinned_non_preemptible',
                              'database', 'database_standby')) not valid;

alter table ledger_entries
    drop constraint ledger_entries_rate_class_check,
    add constraint ledger_entries_rate_class_check
        check (rate_class in ('auto', 'pinned', 'non_preemptible', 'pinned_non_preemptible',
                              'database', 'database_standby')) not valid;

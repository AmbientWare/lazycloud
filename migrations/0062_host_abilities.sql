-- What the host's agent last said its containers can do: run docker_enabled
-- containers, and checkpoint and restore. Null while the host has not said,
-- as before its first session and on an agent that does not report it.
alter table hosts
    add column runs_docker boolean,
    add column checkpoints boolean;

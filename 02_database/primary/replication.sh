# Sourced by the image entrypoint (keep it non-executable): the image's pg_hba
# rule `host all all all` does not cover replication connections.
# Slots reserve WAL from now: two replicas cloning at once otherwise race a
# checkpoint that recycles the WAL the second one still needs.
docker_process_sql <<'SQL'
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD 'replicator'; -- local only: the port is not published
SELECT pg_create_physical_replication_slot('replica1', true);
SELECT pg_create_physical_replication_slot('replica2', true);
SQL
echo "host replication replicator all scram-sha-256" >> "$PGDATA/pg_hba.conf"

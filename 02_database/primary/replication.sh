# Sourced by the image entrypoint (keep it non-executable).
# Slots are created here, not by each replica: two concurrent clones race a checkpoint.
docker_process_sql <<'SQL'
CREATE ROLE replicator WITH REPLICATION LOGIN PASSWORD 'replicator'; -- local only: the port is not published
SELECT pg_create_physical_replication_slot('replica1', true);
SELECT pg_create_physical_replication_slot('replica2', true);
SQL
# The image's `host all all all` rule does not match replication connections.
echo "host replication replicator all scram-sha-256" >> "$PGDATA/pg_hba.conf"

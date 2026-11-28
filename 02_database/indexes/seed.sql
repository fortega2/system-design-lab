-- E5 seed: replaces items with :rows rows, ~:rows/10000 per name, one second apart.
--   podman exec -i lab-02-database-postgres-1 psql -U lab -d lab -v rows=1000000 < 02_database/indexes/seed.sql
\if :{?rows}
\else
  \set rows 1000000
\endif
\timing on

TRUNCATE items RESTART IDENTITY;

INSERT INTO items (name, value, created_at)
SELECT 'user-' || (i % 10000), 'seed', now() - i * interval '1 second'
FROM generate_series(1, :rows) AS i;

-- Fresh statistics, or the planner guesses the table is empty.
VACUUM ANALYZE items;

SELECT count(*) AS rows, pg_size_pretty(pg_table_size('items')) AS table_size FROM items;

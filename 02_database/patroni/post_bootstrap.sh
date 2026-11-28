#!/bin/sh
# Runs once, on the node that initializes the cluster; replicas get it all through WAL.
set -eu
psql -v ON_ERROR_STOP=1 -U postgres -d postgres <<'SQL'
CREATE ROLE lab WITH LOGIN PASSWORD 'lab'; -- not a superuser: the reserved connections stay free (phase 1 E7)
CREATE DATABASE lab OWNER lab;
SQL
psql -v ON_ERROR_STOP=1 -U postgres -d lab -c 'SET ROLE lab' -f /lab/schema/001_items.sql
psql -v ON_ERROR_STOP=1 -U postgres -d lab -f /lab/monitoring/monitoring.sql

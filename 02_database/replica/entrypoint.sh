#!/bin/sh
# Clones the primary on first start only; later starts resume from the data dir.
set -eu

if [ ! -s "$PGDATA/PG_VERSION" ]; then
	mkdir -p "$PGDATA"
	chown postgres:postgres "$PGDATA"
	chmod 700 "$PGDATA"
	# -R writes primary_conninfo and standby.signal; the slot is created by the primary's init.
	gosu postgres pg_basebackup -d "host=postgres user=replicator application_name=$REPLICA_SLOT" \
		-D "$PGDATA" -R -X stream -S "$REPLICA_SLOT"
fi

exec gosu postgres "$@"

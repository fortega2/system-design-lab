# Postgres plus the Patroni agent, which starts and manages Postgres itself.
FROM postgres:18.6-alpine

RUN apk add --no-cache python3 \
	&& python3 -m venv /opt/patroni \
	&& /opt/patroni/bin/pip install --no-cache-dir 'patroni[etcd3]==4.1.5' 'psycopg[binary]==3.3.9'

ENV PATH=/opt/patroni/bin:$PATH
USER postgres
ENTRYPOINT ["patroni", "/etc/patroni.yml"]

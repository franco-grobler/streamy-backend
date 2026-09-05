#!/bin/bash
# Create one database per application inside the shared Postgres container.
#
# The official image only creates the single database named by POSTGRES_DB, so
# every other application gets its database from here. Scripts in
# /docker-entrypoint-initdb.d run once, when the data directory is first
# initialised; adding a name later needs the volume recreated
# (docker compose down -v).
#
# Databases are listed, space separated, in STREAMY_DATABASES.
set -euo pipefail

for database in ${STREAMY_DATABASES:-}; do
	# The maintenance database POSTGRES_DB is already created, and cannot be
	# created twice.
	if [ "$database" = "$POSTGRES_DB" ]; then
		continue
	fi

	echo "init-databases: creating database '$database'"
	psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" <<-SQL
		CREATE DATABASE "$database" OWNER "$POSTGRES_USER";
	SQL
done

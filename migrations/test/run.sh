#!/bin/sh
# Applies every migration in order to an empty Postgres with pgvector, loads a
# fixture, and runs checks.sql. Point it at a throwaway database:
#   DATABASE_URL=postgres://postgres:postgres@localhost:5432/postgres sh migrations/test/run.sh
# PSQL overrides the client, for example "docker exec -i pg psql -U postgres".
set -eu

HERE="$(cd "$(dirname "$0")" && pwd)"
PSQL="${PSQL:-psql ${DATABASE_URL:?set DATABASE_URL or PSQL}}"

apply() {
  echo "applying $(basename "$1")"
  $PSQL -v ON_ERROR_STOP=1 -q < "$1"
}

apply "$HERE/supabase_stub.sql"
for migration in "$HERE"/../[0-9]*.sql; do
  apply "$migration"
done
apply "$HERE/fixture.sql"
apply "$HERE/checks.sql"
echo "all migration checks passed"

#!/usr/bin/env sh
# Stand-in for a framework's migrate CLI. Applies the .sql files in
# fixtures/migrations/ that the `_treeman_e2e_migrations` ledger does not
# list yet, in lexical order, each in one transaction with its ledger row.
# The ledger is what keeps the incremental build correct: it restores an
# ancestor template, ledger included, and runs this on top.
set -eu
: "${DB_DATABASE:?DB_DATABASE not set}"
: "${PG_CONTAINER:?PG_CONTAINER not set}"
dir="$(dirname "$0")/migrations"

# psql_in runs stdin against the database; psql_q prints one query's rows.
psql_in() {
  docker exec -i "$PG_CONTAINER" psql -U postgres -d "$DB_DATABASE" -v ON_ERROR_STOP=1 -q
}
psql_q() {
  docker exec "$PG_CONTAINER" psql -U postgres -d "$DB_DATABASE" -v ON_ERROR_STOP=1 -At -c "$1"
}

echo 'CREATE TABLE IF NOT EXISTS _treeman_e2e_migrations (filename text PRIMARY KEY);' | psql_in

for f in "$dir"/*.sql; do
  [ -e "$f" ] || continue
  base="$(basename "$f")"
  applied="$(psql_q "SELECT count(*) FROM _treeman_e2e_migrations WHERE filename = '$base'")"
  # Anything but a count means the probe broke, and a broken probe read
  # as "applied" is a migration that silently never runs.
  case "$applied" in
    0) ;;
    1) continue ;;
    *)
      echo "migrate: ledger probe for $base returned '$applied', wanted a row count" >&2
      exit 1
      ;;
  esac
  {
    echo 'BEGIN;'
    cat "$f"
    printf "INSERT INTO _treeman_e2e_migrations (filename) VALUES ('%s');\n" "$base"
    echo 'COMMIT;'
  } | psql_in
done

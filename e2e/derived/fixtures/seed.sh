#!/usr/bin/env sh
# The index's seed, in the shape of an app's reindex command: reads the
# worktree's own Postgres database and indexes every `products` row into
# <prefix>products-v1, behind the alias <prefix>products. Each run
# appends "<prefix> <rows read>" to $SEED_LOG.
set -eu
: "${TREEMAN_TARGET_DB:?TREEMAN_TARGET_DB not set}"
: "${PG_CONTAINER:?PG_CONTAINER not set}"
: "${PG_DB:?PG_DB not set}"
: "${OS_URL:?OS_URL not set}"
: "${SEED_LOG:?SEED_LOG not set}"
index="${TREEMAN_TARGET_DB}products-v1"
alias="${TREEMAN_TARGET_DB}products"

# Fails when the database or its table is missing, which is what a seed
# racing its source's prepare meets.
bulk="$(docker exec "$PG_CONTAINER" psql -U postgres -d "$PG_DB" -v ON_ERROR_STOP=1 -At -c "
  SELECT json_build_object('index', json_build_object('_index', '$index', '_id', id::text))::text
         || chr(10) || json_build_object('name', name)::text
    FROM products ORDER BY id")"
rows=0
[ -z "$bulk" ] || rows="$(printf '%s\n' "$bulk" | grep -c '"_index"')"

# One replica, as an index created with defaults has: yellow on a single
# node, which is the source the snapshot's _clone has to take.
curl -fsS -X PUT "$OS_URL/$index" -H 'Content-Type: application/json' \
  -d "{\"settings\":{\"index\":{\"number_of_replicas\":1}},\"aliases\":{\"$alias\":{}}}" >/dev/null
if [ "$rows" -gt 0 ]; then
  resp="$(printf '%s\n' "$bulk" | curl -fsS -X POST "$OS_URL/_bulk?refresh=true" \
    -H 'Content-Type: application/x-ndjson' --data-binary @-)"
  case "$resp" in
    *'"errors":false'*) ;;
    *)
      echo "seed: _bulk reported errors: $resp" >&2
      exit 1
      ;;
  esac
fi
echo "$TREEMAN_TARGET_DB $rows" >>"$SEED_LOG"

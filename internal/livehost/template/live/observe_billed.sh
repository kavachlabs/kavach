#!/usr/bin/env bash
# Print every row of the sink, one per line, in a stable order. Leave out columns
# that differ between runs of the same events, such as created_at or a random id.
set -euo pipefail

# Postgres:
#   docker compose exec -T db psql -U postgres -Atqc \
#     "SELECT json_build_object('event_id', event_id, 'amount', amount) FROM invoice_lines ORDER BY event_id"
# ClickHouse:
#   docker compose exec -T clickhouse clickhouse-client -q \
#     'SELECT event_id, amount FROM billed ORDER BY event_id FORMAT JSONEachRow'

echo "edit .kavach/live/observe_billed.sh first" >&2
exit 1

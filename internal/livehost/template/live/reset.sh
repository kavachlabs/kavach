#!/usr/bin/env bash
# Put the stack back to its starting state. Runs before every replay.
set -euo pipefail

# Postgres:
#   docker compose exec -T db psql -U postgres -qc 'TRUNCATE invoices, usage RESTART IDENTITY'
# ClickHouse:
#   docker compose exec -T clickhouse clickhouse-client -q 'TRUNCATE TABLE usage'
# Redis:
#   docker compose exec -T redis redis-cli FLUSHALL
# In-memory state goes with a restart that waits until the service is ready:
#   docker compose up -d --force-recreate --wait billing

echo "edit .kavach/live/reset.sh first" >&2
exit 1

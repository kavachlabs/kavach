#!/usr/bin/env bash
# Hand one step to the running service. Its records are on stdin, one per line.
# Also set: KAVACH_RECORDS (how many), KAVACH_SOURCE, KAVACH_POSITION, KAVACH_SEQ.
#
# Exit nonzero only if the records could not be delivered. If the service itself
# refused them, print KAVACH_ERROR=<its message>: that counts as its failure.
set -euo pipefail

# Kafka, with all records in one batch (the consumer's poll may still split it):
#   docker compose exec -T kafka kafka-console-producer.sh \
#     --bootstrap-server localhost:9092 --topic usage --batch-size 1000000 --timeout 100
# HTTP, one request per record:
#   while IFS= read -r event; do
#     curl -sS -f -d "$event" http://localhost:3000/usage || echo "KAVACH_ERROR=HTTP $?"
#   done
# Calling the consumer directly, which controls the poll exactly:
#   docker compose exec -T billing bin/rails runner 'UsageConsumer.new.process(STDIN.readlines)'

echo "edit .kavach/live/deliver.sh first" >&2
exit 1

#!/usr/bin/env bash
# Starts DynamoDB Local, creates the scheduler table and loads every policy
# in examples/policies. Uses dummy credentials: DynamoDB Local runs with
# -sharedDb, so the evaluator sees the same data with any credentials.
set -euo pipefail

ENDPOINT="${DYNAMODB_ENDPOINT:-http://localhost:8000}"
TABLE="${TABLE_NAME:-rds-scheduler}"
POLICIES="${POLICIES_DIR:-examples/policies}"
CONTAINER=rds-scheduler-ddb

export AWS_ACCESS_KEY_ID=local AWS_SECRET_ACCESS_KEY=local AWS_REGION="${AWS_REGION:-us-east-1}"
unset AWS_PROFILE
ddb() { aws dynamodb --endpoint-url "$ENDPOINT" "$@"; }

if ! docker ps --format '{{.Names}}' | grep -qx "$CONTAINER"; then
  docker run -d --rm --name "$CONTAINER" -p 8000:8000 amazon/dynamodb-local:latest \
    -jar DynamoDBLocal.jar -sharedDb -inMemory >/dev/null
  for _ in $(seq 30); do ddb list-tables >/dev/null 2>&1 && break; sleep 1; done
fi

if ! ddb describe-table --table-name "$TABLE" >/dev/null 2>&1; then
  ddb create-table --table-name "$TABLE" \
    --attribute-definitions AttributeName=pk,AttributeType=S AttributeName=sk,AttributeType=S \
    --key-schema AttributeName=pk,KeyType=HASH AttributeName=sk,KeyType=RANGE \
    --billing-mode PAY_PER_REQUEST >/dev/null
fi

for f in "$POLICIES"/*.json; do
  id=$(jq -r .db_instance_id "$f")
  item=$(jq -n --arg id "$id" --arg p "$(jq -c . "$f")" '{pk:{S:"POLICY"},sk:{S:$id},policy:{S:$p}}')
  ddb put-item --table-name "$TABLE" --item "$item"
  echo "policy loaded: $id"
done

#!/usr/bin/env bash
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
API_KEY=${API_KEY:-key-alice-0001}
BOT_COUNT=${BOT_COUNT:-200}
DURATION_SECONDS=${DURATION_SECONDS:-60}
KAFKA_CONTAINER=${KAFKA_CONTAINER:-lob-bench-kafka}
INGESTER_CONTAINER=${INGESTER_CONTAINER:-lob-bench-telemetry-ingester}

echo "=== Platform Stress Test (bots=$BOT_COUNT, duration=${DURATION_SECONDS}s) ==="

echo "==> Uploading testdata/fast-orderbook.cpp..."
RESULT=$(curl -sf -X POST "$BASE_URL/v1/submissions" \
  -H "X-API-Key: $API_KEY" \
  -F "file=@testdata/fast-orderbook.cpp" \
  -F "language=cpp")
SUB_ID=$(echo "$RESULT" | jq -r .submission_id)
echo "Submission ID: $SUB_ID"

echo "==> Waiting for build (up to 120s)..."
STATUS=""
for _ in $(seq 1 60); do
  STATUS=$(curl -sf "$BASE_URL/v1/submissions/$SUB_ID" -H "X-API-Key: $API_KEY" | jq -r .status)
  [ "$STATUS" = "ready" ] && break
  [ "$STATUS" = "failed" ] && { echo "BUILD FAILED"; exit 1; }
  sleep 2
done
[ "$STATUS" = "ready" ] || { echo "BUILD TIMED OUT ($STATUS)"; exit 1; }

echo "==> Triggering stress test (bot_count=$BOT_COUNT, duration=${DURATION_SECONDS}s)..."
TEST_ID=$(curl -sf -X POST "$BASE_URL/v1/tests" \
  -H "X-API-Key: $API_KEY" \
  -H "Content-Type: application/json" \
  -d "{\"submission_id\":\"$SUB_ID\",\"duration_seconds\":$DURATION_SECONDS,\"bot_count\":$BOT_COUNT}" | jq -r .test_id)
echo "Test ID: $TEST_ID"

PEAK_TPS=0
echo "==> Waiting for test completion (sampling live TPS/lag/RSS)..."
for _ in $(seq 1 90); do
  TR=$(curl -sf "$BASE_URL/v1/tests/$TEST_ID" -H "X-API-Key: $API_KEY")
  STATUS=$(echo "$TR" | jq -r .test.status)
  TPS=$(echo "$TR" | jq -r '.live_metrics.tps // "0"')
  P50=$(echo "$TR" | jq -r '.live_metrics.p50_latency_us // "0"')
  P99=$(echo "$TR" | jq -r '.live_metrics.p99_latency_us // "0"')
  echo "  Status: $STATUS | tps=$TPS | p50=${P50}us | p99=${P99}us"
  PEAK_TPS=$(awk -v a="$PEAK_TPS" -v b="$TPS" 'BEGIN{print (b+0 > a+0) ? b : a}')
  [ "$STATUS" = "completed" ] && break
  [ "$STATUS" = "failed" ] && { echo "TEST FAILED"; exit 1; }
  sleep 2
done

echo "==> Final GET /v1/tests/$TEST_ID:"
curl -sf "$BASE_URL/v1/tests/$TEST_ID" -H "X-API-Key: $API_KEY" | jq .

echo "==> Final Leaderboard:"
curl -sf "$BASE_URL/v1/leaderboard" | jq .

if command -v docker >/dev/null 2>&1; then
  echo "==> Kafka Consumer Group Lag ($KAFKA_CONTAINER / telemetry-ingesters):"
  docker exec "$KAFKA_CONTAINER" /bin/kafka-consumer-groups \
    --bootstrap-server localhost:9092 --describe --group telemetry-ingesters || true
  echo "==> Telemetry Ingester Memory RSS ($INGESTER_CONTAINER):"
  docker stats --no-stream --format "{{.Name}}: MemUsage={{.MemUsage}} CPU={{.CPUPerc}}" "$INGESTER_CONTAINER" || true
fi
echo "==> Recorded peak live TPS: $PEAK_TPS"
echo "=== STRESS TEST COMPLETED ==="

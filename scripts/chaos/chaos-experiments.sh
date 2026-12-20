#!/usr/bin/env bash
# Chaos experiments against a running LOB-bench Docker Compose stack.
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
API_KEY=${API_KEY:-key-alice-0001}
KAFKA_CONTAINER=${KAFKA_CONTAINER:-lob-bench-kafka}
CONTROL_PLANE_CONTAINER=${CONTROL_PLANE_CONTAINER:-lob-bench-control-plane}
INGESTER_CONTAINER=${INGESTER_CONTAINER:-lob-bench-telemetry-ingester}

exp=${1:-help}

ensure_submission() {
  local res sub status
  res=$(curl -sf -X POST "$BASE_URL/v1/submissions" -H "X-API-Key: $API_KEY" \
    -F "file=@testdata/fast-orderbook.cpp" -F "language=cpp")
  sub=$(echo "$res" | jq -r .submission_id)
  for _ in $(seq 1 60); do
    status=$(curl -sf "$BASE_URL/v1/submissions/$sub" -H "X-API-Key: $API_KEY" | jq -r .status)
    [ "$status" = "ready" ] && { echo "$sub"; return 0; }
    [ "$status" = "failed" ] && { echo "build failed" >&2; return 1; }
    sleep 2
  done
  echo "build timeout" >&2
  return 1
}

wait_test_completed() {
  local test_id=$1
  local max_wait_iters=${2:-90}
  local status score
  for _ in $(seq 1 "$max_wait_iters"); do
    local tr
    tr=$(curl -sf "$BASE_URL/v1/tests/$test_id" -H "X-API-Key: $API_KEY" 2>/dev/null || true)
    if [ -n "$tr" ]; then
      status=$(echo "$tr" | jq -r .test.status)
      score=$(echo "$tr" | jq -r .test.final_score)
      echo "  [wait $test_id] status=$status final_score=$score"
      if [ "$status" = "completed" ]; then
        [ "$score" != "null" ] || { echo "FAIL: completed with null final_score"; return 1; }
        return 0
      fi
      [ "$status" = "failed" ] && { echo "FAIL: test transitioned to failed"; return 1; }
    fi
    sleep 2
  done
  echo "FAIL: test $test_id did not complete in time"
  return 1
}

case "$exp" in
  kafka_broker_death)
    echo "=== Chaos: Kafka Broker Restart ==="
    docker restart "$KAFKA_CONTAINER"
    sleep 25
    docker exec "$KAFKA_CONTAINER" /bin/kafka-consumer-groups \
      --bootstrap-server localhost:9092 --describe --group telemetry-ingesters || true
    ;;

  control_plane_kill_during_test)
    echo "=== Chaos: docker kill $CONTROL_PLANE_CONTAINER mid-test ==="
    SUB_ID=$(ensure_submission)
    # Use duration 90s so DetectOrphans (>60s stale heartbeat) recovers while remaining > 0.
    TEST_ID=$(curl -sf -X POST "$BASE_URL/v1/tests" -H "X-API-Key: $API_KEY" -H "Content-Type: application/json" \
      -d "{\"submission_id\":\"$SUB_ID\",\"duration_seconds\":90,\"bot_count\":10}" | jq -r .test_id)
    echo "Started test $TEST_ID (duration=90s); waiting 10s before SIGKILL..."
    sleep 10
    docker kill "$CONTROL_PLANE_CONTAINER"
    echo "Killed $CONTROL_PLANE_CONTAINER; restarting via docker start..."
    sleep 2
    docker start "$CONTROL_PLANE_CONTAINER"
    echo "Waiting for control-plane /v1/health..."
    for _ in $(seq 1 30); do
      curl -sf "$BASE_URL/v1/health" >/dev/null 2>&1 && break
      sleep 1
    done
    echo "Waiting up to 150s for orphan recovery and test completion..."
    wait_test_completed "$TEST_ID" 75
    docker compose logs --tail=25 control-plane 2>/dev/null || docker logs --tail=25 "$CONTROL_PLANE_CONTAINER"
    ;;

  ingester_kill_during_test)
    echo "=== Chaos: docker kill $INGESTER_CONTAINER mid-test ==="
    SUB_ID=$(ensure_submission)
    TEST_ID=$(curl -sf -X POST "$BASE_URL/v1/tests" -H "X-API-Key: $API_KEY" -H "Content-Type: application/json" \
      -d "{\"submission_id\":\"$SUB_ID\",\"duration_seconds\":45,\"bot_count\":20}" | jq -r .test_id)
    echo "Started test $TEST_ID (duration=45s); waiting 12s before SIGKILL..."
    sleep 12
    docker kill "$INGESTER_CONTAINER"
    echo "Killed $INGESTER_CONTAINER; letting bots accumulate Kafka lag for 5s before restart..."
    sleep 5
    docker start "$INGESTER_CONTAINER"
    echo "Waiting for test completion and Kafka replay..."
    wait_test_completed "$TEST_ID" 45
    docker exec "$KAFKA_CONTAINER" /bin/kafka-consumer-groups \
      --bootstrap-server localhost:9092 --describe --group telemetry-ingesters || true
    curl -sf "$BASE_URL/v1/tests/$TEST_ID" -H "X-API-Key: $API_KEY" | jq .
    ;;

  all)
    "$0" control_plane_kill_during_test
    "$0" ingester_kill_during_test
    ;;

  *)
    echo "usage: $0 {control_plane_kill_during_test|ingester_kill_during_test|kafka_broker_death|all}"
    exit 1
    ;;
esac

#!/usr/bin/env bash
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}

echo "=== Multi-Contestant Platform Test ==="

upload_and_start() {
  local name=$1
  local key=$2
  local file=$3

  echo "==> [$name] Uploading $file..." >&2
  RESULT=$(curl -sf -X POST "$BASE_URL/v1/submissions" -H "X-API-Key: $key" -F "file=@$file" -F "language=cpp")
  SUB_ID=$(echo "$RESULT" | jq -r .submission_id)

  echo "==> [$name] Waiting for build (submission=$SUB_ID)..." >&2
  for _ in $(seq 1 60); do
    STATUS=$(curl -sf "$BASE_URL/v1/submissions/$SUB_ID" -H "X-API-Key: $key" | jq -r .status)
    [ "$STATUS" = "ready" ] && break
    [ "$STATUS" = "failed" ] && { echo "[$name] BUILD FAILED" >&2; return 1; }
    sleep 2
  done
  [ "$STATUS" = "ready" ] || { echo "[$name] BUILD TIMED OUT (status=$STATUS)" >&2; return 1; }

  echo "==> [$name] Starting test..." >&2
  TEST_RESULT=$(curl -sf -X POST "$BASE_URL/v1/tests" -H "X-API-Key: $key" -H "Content-Type: application/json" \
    -d "{\"submission_id\": \"$SUB_ID\", \"duration_seconds\": 30, \"bot_count\": 10}")
  echo "$TEST_RESULT" | jq -r .test_id
}

echo "1. Deploying all 4 contestants..."
TEST_ALICE=$(upload_and_start "Alice (Fast)"   "key-alice-0001" "testdata/fast-orderbook.cpp")
TEST_BOB=$(upload_and_start   "Bob (Sample)"   "key-bob-0002"   "testdata/sample-orderbook.cpp")
TEST_CAROL=$(upload_and_start "Carol (Slow)"   "key-carol-0003" "testdata/slow-orderbook.cpp")
TEST_DAVE=$(upload_and_start  "Dave (Buggy)"   "key-dave-0004"  "testdata/buggy-orderbook.cpp")

echo "2. Waiting for tests to complete (up to 120s)..."
for _ in $(seq 1 60); do
  S_ALICE=$(curl -sf "$BASE_URL/v1/tests/$TEST_ALICE" -H "X-API-Key: key-alice-0001" | jq -r .test.status)
  S_BOB=$(curl -sf   "$BASE_URL/v1/tests/$TEST_BOB"   -H "X-API-Key: key-bob-0002"   | jq -r .test.status)
  S_CAROL=$(curl -sf "$BASE_URL/v1/tests/$TEST_CAROL" -H "X-API-Key: key-carol-0003" | jq -r .test.status)
  S_DAVE=$(curl -sf  "$BASE_URL/v1/tests/$TEST_DAVE"  -H "X-API-Key: key-dave-0004"  | jq -r .test.status)

  echo "  Status -> Alice: $S_ALICE | Bob: $S_BOB | Carol: $S_CAROL | Dave: $S_DAVE"
  if [ "$S_ALICE" = "completed" ] && [ "$S_BOB" = "completed" ] && [ "$S_CAROL" = "completed" ] && [ "$S_DAVE" = "completed" ]; then
    break
  fi
  sleep 2
done

echo "3. Checking GET /v1/tests/{id} final_score and status:"
for pair in \
  "Alice:$TEST_ALICE:key-alice-0001" \
  "Bob:$TEST_BOB:key-bob-0002" \
  "Carol:$TEST_CAROL:key-carol-0003" \
  "Dave:$TEST_DAVE:key-dave-0004"; do
  IFS=: read -r who tid key <<< "$pair"
  RESP=$(curl -sf "$BASE_URL/v1/tests/$tid" -H "X-API-Key: $key")
  STATUS=$(echo "$RESP" | jq -r .test.status)
  SCORE=$(echo "$RESP" | jq -r .test.final_score)
  echo "  $who ($tid): status=$STATUS final_score=$SCORE"
  [ "$STATUS" = "completed" ] || { echo "FAIL: $who test not completed ($STATUS)"; exit 1; }
  [ "$SCORE" != "null" ] || { echo "FAIL: $who final_score is null"; exit 1; }
done

echo "4. Final Leaderboard Rankings:"
LB=$(curl -sf "$BASE_URL/v1/leaderboard")
echo "$LB" | jq .

echo "=== MULTI-TEST FINISHED ==="

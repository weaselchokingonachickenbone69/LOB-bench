# LOB-bench

A distributed platform for evaluating limit order book (LOB) implementations under realistic market load. Contestants upload C++, Rust, Go, or Python source code; the platform builds it into a hardened Docker sandbox, drives it with simulated trading bots across persistent connections, validates every fill against an authoritative shadow matching engine, and ranks contestants on a live WebSocket leaderboard.

The whole stack runs locally with Docker Compose across **4 Go services** and **3 data stores** (Kafka, Redis, and TimescaleDB/Postgres 16), plus a React frontend.

> **Architecture deep dive:** See [DESIGN.md](DESIGN.md) for data contracts, failure modes, scoring weights, and architecture decision records.

## Table of contents

- [How it works](#how-it-works)
- [Services & stores](#services--stores)
- [Measured benchmarks](#measured-benchmarks)
- [Repository layout](#repository-layout)
- [Quick start](#quick-start)
- [Configuration](#configuration)
- [Make targets](#make-targets)
- [Contestant guide](#contestant-guide)
- [Order book API contract](#order-book-api-contract)
- [Correctness and anti-cheat](#correctness-and-anti-cheat)
- [Scoring](#scoring)
- [Engineering decisions](#engineering-decisions)
- [Security model](#security-model)
- [Observability](#observability)

## How it works

```
Contestant / React Frontend (:3000 -> Nginx proxy)
   |
   v
control-plane (:8080) <---> TimescaleDB / Postgres 16 (submissions BYTEA, tests, hypertables)
   |                         Redis (live metrics cache, rate limits, leader lock, pub/sub)
   |
   +--> Kafka [build-jobs, 4p] ------> build-worker
   |                                      |  multi-stage Docker build + Trivy + seccomp sandbox
   |                                      |  emits CONTAINER_READY / CONTAINER_CRASHED
   +<-- Kafka [test-commands, 4p] <-------+
   |
   |  StateMachine CAS (pending -> running -> stopping -> completed/failed)
   +--> Kafka [test-commands, 4p] (DISPATCH_TEST / STOP_TEST)
                                          |
                                          v
                                      bot-fleet (:8085 metrics)
                                          |  serialized correctness_phase, then concurrent load
                                          |  (market_maker, aggressive_taker, spammer, whale)
                                          v
                                   [Contestant Sandbox :8080 on internal network]
                                          |
                                          v
                              Kafka [bot-telemetry, 16p]
                                          |
                                          v
                              telemetry-ingester (:8083)
                                  - ReorderBuffer (100ms sequence sort)
                                  - ShadowBook exact + hard-violation validation
                                  - HDR histogram percentiles + sustained TPS
                                  - Synchronous pgx.CopyFrom BEFORE Kafka commit -> TimescaleDB
                                  - 1s snapshot -> Redis (metrics:<contestant_id>)
                                          |
                                          v
                              control-plane Scorer + WebSocket Hub (/ws)
                                          |
                                          v
                              React Frontend (Leaderboard, Submit, Results, Login)
```

1. **Upload & storage:** A contestant uploads a `.zip` or `.cpp` submission to `control-plane` (`POST /v1/submissions`, max 5 MB). It checks zip-bomb ratios, stores `artifact_bytes` in `submissions` (`BYTEA`) inside TimescaleDB, and publishes a JSON `BuildJob` to `build-jobs`.
2. **Isolated build:** `build-worker` reads the source bytes from Postgres, runs a multi-stage Docker build, scans the image (when Trivy is present), launches a confined container on the internal `lob-bench-contestant-isolated` network, probes `/health`, and publishes `CONTAINER_READY` onto `test-commands`.
3. **Race-free test orchestration:** `POST /v1/tests` creates a `pending` row (with `target_ip`, `target_port`, `duration_seconds`) and invokes `StateMachine.StartTest` directly. Postgres `CASStatus` transitions `pending -> running` atomically, stamps heartbeats, clears stale Redis metrics, arms the test timer, and emits `DISPATCH_TEST` onto `test-commands`.
4. **Two-phase bot evaluation:** `bot-fleet` resets the contestant book via `POST /reset`, runs the serialized 22-order `correctness_phase` (one request at a time with monotonic sequence numbers, covering resting/crossing/partial/reject/cancel, best-price priority, FIFO time priority, and `ALREADY_FILLED`), and then spawns concurrent personas over a shared HTTP keep-alive connection pool scaled to `bot_count`.
5. **Durable stream processing:** `telemetry-ingester` buffers events in a backpressure-bounded 100ms `ReorderBuffer` (`20,000`-slot semaphore, exponential-backoff retry on write error), splits validation by phase (`PhaseCorrectness` runs full `ShadowBook` matching; `PhaseLoad` checks ordering-independent hard violations without full matching), updates event-time TPS + HDR histograms, executes synchronous `TimescaleWriter.WriteBatch` (`COPY`) **before** mutating aggregator state or committing per-partition high-water-mark Kafka offsets, and checkpoints `ShadowBook` liquidity facts + correctness counters to Redis for mid-test crash recovery.
6. **Unified scoring & fan-out:** `control-plane`'s Redis-leader-guarded scorer ranks active entries every 500ms, publishes to `leaderboard:updates`, and every `control-plane` replica broadcasts to connected `/ws` clients. On completion, `StopTest` transitions `running -> stopping -> completed`, waits for final flush, and commits `ended_at` and `final_score`.

## Services & stores

| Component | Language / Engine | Role |
|---|---|---|
| `control-plane` | Go (`:8080`) | Unified REST ingress, auth/rate-limiting, test lifecycle state machine & orphan crash recovery, unified scorer, WebSocket hub |
| `build-worker` | Go | Compiles submissions from Postgres `BYTEA`, runs multi-stage Docker builds, enforces sandbox confinement, emits `CONTAINER_READY` / `CONTAINER_CRASHED` |
| `bot-fleet` | Go (`:8085`) | Consumes `test-commands`, runs serialized correctness checks + concurrent load (`market_maker`, `aggressive_taker`, `spammer`, `whale`), emits Kafka telemetry |
| `telemetry-ingester` | Go (`:8083`) | 100ms sequence reorder buffer, authoritative `ShadowBook` validation, HDR latency histograms, synchronous `CopyFrom` persistence, historical query API |
| `frontend` | React, TypeScript (`:3000`) | Live leaderboard, submission uploader, normalized results breakdown, API key login |
| `kafka` | Confluent Kafka (KRaft) | 3 topics (`build-jobs` 4p, `test-commands` 4p, `bot-telemetry` 16p) |
| `redis` | Redis 7.2 | Per-contestant live metrics hashes, rate limiting, recovery locks, `leaderboard:updates` pub/sub |
| `timescaledb` | TimescaleDB (Postgres 16) | Single SQL store for relational tables (`contestants`, `submissions`, `tests`) and telemetry hypertables (`latency_samples`, `tps_samples`, `test_summaries`) |

## Measured benchmarks

Measured locally on the Docker Compose stack (single host, 4 Go services + 3 stores, post-hardening verification run — 7/7 tests `completed`, 0 timeouts, 0 load-phase hard violations across 1,731,626 total orders):

### Multi-contestant run (`scripts/local-dev/multi-contestant-test.sh`, 30s, 10 bots each)

| Contestant | Submission | Rank | Composite Score | P50 (µs) | P90 (µs) | P99 (µs) | Event TPS | Orders | Correctness Rate |
|---|---|---:|---:|---:|---:|---:|---:|---:|---:|
| Alice | `testdata/fast-orderbook.cpp` | 1 | `100.00` | `359` | `637` | `1,450` | `2,084.4` | `62,548` | `100.0%` (`22/22`) |
| Bob | `testdata/sample-orderbook.cpp` | 2 | `60.85` | `873` | `1,494` | `2,840` | `1,394.6` | `41,847` | `100.0%` (`22/22`) |
| Dave | `testdata/buggy-orderbook.cpp` | 3 | `58.80` | `912` | `1,524` | `2,850` | `1,359.1` | `40,770` | `54.5%` (`12/22`) |
| Carol | `testdata/slow-orderbook.cpp` | 4 | `20.00` | `2,789` | `3,595` | `5,036` | `855.9` | `25,680` | `100.0%` (`22/22`) |

*(All three honest baselines pass the expanded 22-order suite including best-price priority, FIFO time priority, and `ALREADY_FILLED`; Dave is penalized to `54.5%` and drops below Bob.)*

### Stress benchmark (`scripts/local-dev/stress-test.sh`, `fast-orderbook.cpp`, 200 bots, 60s)

| Metric | Measured Result |
|---|---|
| Total orders delivered (60s run) | `1,158,298` orders (`1,623,329` cumulative partition offset on p13) |
| Event-time TPS / Wall TPS | `19,300.9` event-time / `18,526.3` wall |
| HTTP round-trip latency | `P50: 1,320 µs`, `P90: 3,528 µs`, `P99: 8,612 µs` *(full tail retained; `lastSeq` dedup applies only to `PhaseCorrectness`)* |
| Correctness / hard violations / timeouts | `100.0%` (`22/22`) / `0` / `0` |
| Kafka consumer lag (`telemetry-ingesters`) | `0` across all active partitions |
| Container memory footprint (`docker stats`) | `telemetry-ingester`: `13.11 MiB` idle *(down from `1.529 GiB` before PhaseLoad matching bypass)*; `control-plane`: `9.56 MiB`; `bot-fleet`: `17.79 MiB`; `timescaledb`: `1.187 GiB` |

*(During the standalone 200-bot stress run, Alice's `final_score=60.00` reflects min-max normalization against the 10-bot field: `40.0` TPS + `0.0` P99 + `20.0` correctness, since 200-bot P99 `8,612 µs` exceeded Carol's 10-bot P99 `5,036 µs`.)*

### Chaos & security verification

- **`control_plane_kill_during_test` (90s)**: Killed `lob-bench-control-plane` via `docker kill` mid-test and restarted it; orphan recovery detected the stale heartbeat, claimed recovery conditionally (`status IN ('running','stopping')`), probed `/health` over `lob-bench-contestant-isolated`, re-armed the remaining timer, and finished with `status=completed`, `final_score=100.00` (`202,485` orders, `22/22` correct, `P50 224 µs`, `P99 599 µs`).
- **`ingester_kill_during_test` (45s)**: Killed `lob-bench-telemetry-ingester` mid-test, let Kafka backlog build, restarted the ingester, hydrated `ShadowBook` liquidity facts plus correctness and `total_orders`/`valid_orders` checkpoints from Redis (`shadow:facts:*`, `shadow:prices:*`, `metrics:*`), replayed uncommitted Kafka offsets to `lag=0` with correctness-only `lastSeq` deduplication, and completed with `status=completed`, `final_score=100.00` (`199,998` orders, `22/22` correct, `0` hard violations, `P50 257 µs`, `P99 680 µs` — fixing the prior `100 → 80` drop).
- **Container & API security (`container_escape_test.sh`, `pentest.sh`)**: Verified external egress `BLOCKED`, rootfs `READONLY`, seccomp/`cap-drop=ALL` mount `BLOCKED`, and HTTP status enforcement (`401` missing/invalid/non-admin keys, `404` unknown resources, `400` invalid languages).

## Repository layout

```
.
├── services/                    Go microservices (one Go module each)
│   ├── control-plane/           REST + WebSocket + Orchestrator + Scorer (:8080)
│   ├── build-worker/            Docker sandbox builder & health monitor
│   ├── bot-fleet/               Multi-persona HTTP load generator & Prometheus metrics
│   └── telemetry-ingester/      Reorder buffer, ShadowBook, HDR histograms, COPY writer
├── frontend/                    React + Vite + TypeScript UI (Leaderboard, Submit, Results, Login)
├── migrations/                  Unified SQL migrations (001..006) applied to TimescaleDB
├── testdata/                    Benchmark C++ order books (fast, sample, slow, buggy)
├── tests/                       Correctness and integration scripts
├── scripts/                     Local dev, chaos, stress, and security verification scripts
├── infra/                       Seccomp profile (contestant-profile.json) and nginx configs
├── docker-compose.yml           Full local 4-service / 3-store stack
├── docker-compose.dev.yml       Infrastructure-only stack (Kafka, Redis, TimescaleDB)
├── Makefile                     Developer workflows
└── .env.example                 Documented environment variables
```

## Quick start

Prerequisites: Docker 24+, Docker Compose v2, Go 1.26+, Node 20+.

```bash
cp .env.example .env             # optional; Compose defaults work out of the box
make up
make smoke-test
```

Service URLs:

| App / Endpoint | URL |
|---|---|
| Frontend | http://localhost:3000 |
| Control Plane (REST API, `/ws`, `/metrics`, `/v1/health`) | http://localhost:8080 |
| Telemetry Ingester (`/v1/metrics/*`, `/v1/analysis/*`, `/metrics`) | http://localhost:8083 |
| Bot Fleet (`/metrics`, `/healthz`) | http://localhost:8085 |

To run Go services locally against infrastructure containers:

```bash
make dev                         # starts Kafka, Redis, TimescaleDB
make migrate && make seed
cd services/control-plane && go run .
```

## Configuration

Every environment variable is documented in `.env.example`. Key groups:

- **Kafka**: `KAFKA_BROKERS`, `BUILD_JOBS_TOPIC`, `TEST_COMMANDS_TOPIC`, `BOT_TELEMETRY_TOPIC`.
- **Stores**: `DATABASE_DSN` (single TimescaleDB/Postgres 16 DSN) and `REDIS_URL`.
- **Sandbox**: `SANDBOX_MEMORY_LIMIT`, `SANDBOX_CPU_CORES`, `CONTESTANT_NETWORK` (`lob-bench-contestant-isolated`), `SECCOMP_PROFILE`, `APPARMOR_PROFILE`, `SANDBOX_STRICT`.
- **Orchestration & Testing**: `HEARTBEAT_INTERVAL_SECONDS`, `ORPHAN_DETECTION_SECONDS`, `BOT_REQUEST_TIMEOUT_MS`, `TEST_DEFAULT_DURATION_SECONDS`, `TEST_DEFAULT_BOT_COUNT`, `REORDER_BUFFER_MS`.
- **Auth**: `ADMIN_API_KEY`, `INTERNAL_API_TOKEN`.

## Make targets

| Target | Description |
|---|---|
| `make up` | Start the full local stack |
| `make dev` | Start infrastructure only (Kafka, Redis, TimescaleDB) |
| `make down` | Stop all containers |
| `make logs SVC=control-plane` | Tail logs for a service |
| `make migrate` | Apply `migrations/*.sql` to TimescaleDB |
| `make seed` | Seed local dev contestants (`key-alice-0001`..`key-eve-0005`) |
| `make build` | Build service Docker images and frontend bundle |
| `make test` | Run unit tests for all 4 Go services |
| `make test-race` | Run Go unit tests with `-race` |
| `make lint` | Run `go vet` across all 4 services |
| `make smoke-test` | End-to-end verification against running stack |
| `make check-kafka-lag` | Inspect Kafka `telemetry-ingesters` consumer lag |

## Contestant guide

1. Implement an HTTP/1.1 server on port `8080` supporting `POST /order`, `POST /cancel`, `GET /health`, and `POST /reset` (see [testdata/fast-orderbook.cpp](testdata/fast-orderbook.cpp) for an `epoll` + `keep-alive` + O(1) cancel reference or [testdata/sample-orderbook.cpp](testdata/sample-orderbook.cpp) for a minimal baseline).
2. Test locally:
   ```bash
   ORDER_BOOK_URL=http://localhost:8080 bash tests/correctness/run.sh
   ```
3. Submit source (`.zip` or `.cpp`, up to 5 MB) and trigger a test via the UI or REST API:
   ```bash
   curl -X POST http://localhost:8080/v1/submissions \
     -H "X-API-Key: key-alice-0001" \
     -F "file=@testdata/fast-orderbook.cpp" -F "language=cpp"
   ```

## Order book API contract

### `POST /order`

Request:
```json
{ "order_id": "ord_xxx", "type": "LIMIT_BUY|LIMIT_SELL|MARKET_BUY|MARKET_SELL", "price": 100.50, "quantity": 10 }
```
Response:
```json
{ "order_id": "ord_xxx", "status": "FILLED|PARTIAL|PENDING|REJECTED",
  "filled_price": 100.50, "filled_quantity": 10, "remaining_quantity": 0 }
```

### `POST /cancel`

Request:
```json
{ "order_id": "ord_xxx" }
```
Response:
```json
{ "order_id": "ord_xxx", "status": "CANCELLED|NOT_FOUND|ALREADY_FILLED" }
```

### `GET /health` & `POST /reset`

- `GET /health`: returns `200` `{"status":"ok"}` within 3 seconds of startup.
- `POST /reset`: clears all resting orders and filled-ID history before each test.

## Correctness and anti-cheat

1. **Serialized correctness phase (`bots/correctness_phase.go`)**: Before load bots start, a single serialized sender runs a 22-order script covering resting limits (`PENDING`), immediate crosses (`FILLED`), partial multi-level fills (`PARTIAL`), empty-book market orders (`REJECTED`), cancels (`CANCELLED` / `NOT_FOUND`), best-price priority, FIFO time priority, and `ALREADY_FILLED`. Exact status, quantity, and cent-level price matching produce the correctness baseline.
2. **Hard-violation checks (`shadowbook/correctness_validator.go`)**: Under concurrent load, `PhaseLoad` skips full order-book matching (keeping ingester memory bounded) and validates ordering-independent impossibilities (negative quantities, overfills, no liquidity, impossible crosses, unquoted fill prices). Per-`(contestant_id, test_id)` `BookKey` isolation prevents trailing events from resetting newer tests.

## Scoring

```
composite_score = 0.40 * norm(tps)
                + 0.40 * (1 - norm(p99))
                + 0.20 * correctness_rate
```

Metrics are min-max normalized across qualified contestants (`valid_orders >= 100`) and scaled to `0..100`. `control-plane/scorer` is the single scoring authority for both the 500ms WebSocket ticker and final persisted `tests.final_score`.

## Engineering decisions

1. **Unified control-plane state machine (`control-plane/orchestrator/state_machine.go`)**: Postgres `CASStatus`/`CASStatusFrom` (`pending -> running -> stopping -> completed/failed`), a partial unique index (`uq_tests_one_active_per_contestant`), and guarded `ClaimRecovery` eliminate `START_TEST` and concurrent-launch races. `DISPATCH_TEST` and `STOP_TEST` share the `contestant_id` partition key.
2. **JSON over 3 Kafka topics**: `build-jobs`, `test-commands`, and `bot-telemetry` carry explicit JSON payloads across the 4 Go services without generated Protobuf drift.
3. **Synchronous `CopyFrom`, backpressure & Redis checkpointing (`telemetry-ingester`)**: `ReorderBuffer` bounds memory with a `20,000`-slot semaphore, retries failed `pgx.CopyFrom` batches with exponential backoff (`100ms`–`2s`), and commits only the highest offset per `(topic, partition)` after persistence succeeds. `Pipeline.ProcessBatch` deduplicates serialized `PhaseCorrectness` replays with `lastSeq` (leaving concurrent `PhaseLoad` tails/timeouts untouched), checkpoints `ShadowBook` liquidity facts (`shadow:facts:*`, `shadow:prices:*`) plus correctness and `total_orders`/`valid_orders` counters to Redis, and historical queries deduplicate replays with `DISTINCT ON (sent_at_ns, bot_id, order_id)`.
4. **Phase-split validation, event-time TPS & O(1) order books**: Skipping full `ShadowBook` matching during `PhaseLoad` cut `telemetry-ingester` RSS from `1.53 GiB` to `15–60 MiB`; event-time `TPSCounter` eliminates backlog drain bursts; `fast-orderbook.cpp` uses an `epoll` keep-alive loop, `int64_t` price keys, O(1) iterator cancels, and a bounded 100k `filledOrderRing`.
5. **Redis leader-guarded scoring & non-blocking WS fan-out**: A short Redis `SETNX` lock (`lock:leaderboard_scorer`) lets horizontally scaled `control-plane` pods compute once per tick, broadcast via `leaderboard:updates`, and drop slow WebSocket clients without blocking peers.

## Security model

- **Dual-homed isolation**: Contestant sandboxes attach only to the `internal: true` bridge (`lob-bench-contestant-isolated`), with zero route to Kafka, Redis, or TimescaleDB. `control-plane`, `build-worker`, and `bot-fleet` sit on both networks cleanly.
- **Fail-closed confinement (`build-worker/sandbox.go`)**: `CapDrop ALL`, `no-new-privileges`, `65534:65534` user, read-only rootfs, size-capped `noexec,nosuid` `/tmp`, `pids-limit=50`, CPU core pinning, memory/swap cap, and the tightened syscall allowlist in [infra/docker/contestant/seccomp/contestant-profile.json](infra/docker/contestant/seccomp/contestant-profile.json).
- **API & upload safety**: Zip-bomb/zip-slip verification on bounded 5 MB uploads, Postgres `BYTEA` artifact storage (no separate object store surface), API-key & constant-time admin auth, and atomic Lua Redis rate limiting.

## Observability

```bash
make logs SVC=telemetry-ingester        # tail service logs
make check-kafka-lag                    # inspect consumer lag on telemetry-ingesters
curl -s localhost:8080/metrics | head   # control-plane Prometheus metrics
curl -s localhost:8085/metrics | head   # bot-fleet Prometheus metrics
curl -s localhost:8083/metrics | head   # telemetry-ingester Prometheus metrics
curl -s localhost:8080/v1/health        # dependency health (DB, Redis, Kafka)
```

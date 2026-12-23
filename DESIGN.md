# LOB-bench: Architecture and Design Document

A distributed benchmarking and hosting platform that evaluates contestant-submitted
order book implementations under realistic, high-velocity market load. Contestants
upload C++, Rust, Go, or Python source code; the platform compiles it into a hardened
sandbox, drives it with a fleet of simulated trading bots, validates every fill against an
authoritative reference matching engine, and ranks all contestants on a live leaderboard
scored by throughput, tail latency, and correctness.

This document describes the consolidated **4-service / 3-store** architecture, the data
contracts between services, the failure modes the platform survives, and the measured
benchmarks from end-to-end, stress, and chaos runs.

---

## 1. System Overview

LOB-bench consists of four focused Go services and a React single-page application backed
by three data stores:

```
Contestant / Frontend (React :3000)
   |
   v
control-plane (Go :8080) <---> TimescaleDB / Postgres 16 + Redis
   |
   +--> Kafka [build-jobs] --------> build-worker
   |                                    | (multi-stage build, Trivy, seccomp sandbox)
   +<-- Kafka [test-commands] <---------+ (CONTAINER_READY / CONTAINER_CRASHED)
   |
   |  (Postgres CAS pending->running -> DISPATCH_TEST / STOP_TEST)
   +--> Kafka [test-commands] -----> bot-fleet (:8085)
                                        |
                                        v
                               [Contestant Sandbox :8080]
                                        |
                                        v
                              Kafka [bot-telemetry (16p)]
                                        |
                                        v
                              telemetry-ingester (:8083)
                                  |             |
                                  v             v
                             TimescaleDB      Redis (metrics:<id>, pub/sub)
                             (synchronous)      |
                                                v
                                         control-plane (/ws fan-out)
```

Three core requirements shape every component:

1. **Results must be trustworthy.** Contestants control sandbox code and are motivated
   to cheat. Correctness is decided by a platform-owned shadow matching engine
   (`telemetry-ingester/shadowbook`), never trusted from self-reported fills.
2. **The platform must survive its own load.** Telemetry ingestion commits Kafka offsets
   only after synchronous `CopyFrom` persistence completes, bounds histogram memory per
   contestant, and prunes empty order-book levels on cancel.
3. **Hostile code stays contained.** A contestant container sits on an internal Docker
   bridge (`lob-bench-contestant-isolated`, `internal: true`) with dropped capabilities,
   a fail-closed seccomp profile, read-only rootfs, and a 50-PID limit.

---

## 2. High-Level Architecture (4 Services / 3 Stores)

| Component | Type | Responsibility |
|---|---|---|
| `control-plane` | Go (`:8080`) | Authenticated REST ingress (`POST /v1/submissions`, `POST /v1/tests`, `/v1/leaderboard`), Postgres-backed test state machine (`pending -> running -> stopping -> completed/failed`, partial unique index, `CASStatusFrom`), `contestant_id`-keyed Kafka commands, heartbeat orphan recovery (`ClaimRecovery`), single canonical scorer (`MinValidOrders = 100`), and horizontally scalable WebSocket hub (`/ws`) via Redis pub/sub. |
| `build-worker` | Go | Consumes `build-jobs` with contiguous per-partition offset tracking, reads `filename` and `artifact_bytes` directly from TimescaleDB `submissions`, runs zip-bomb/path checks, executes multi-stage container builds (JSON stream error parsing) and JSON Trivy CVE scans, launches hardened sandboxes (`epoll_pwait`/`epoll_pwait2` seccomp, `AARCH64` arch map), cleans up failed probes via `CleanupRaw`, preserves live sandboxes across graceful restarts, and emits `CONTAINER_READY` / `CONTAINER_CRASHED`. |
| `bot-fleet` | Go (`:8085`) | Consumes `DISPATCH_TEST`, `STOP_TEST`, and `CONTAINER_CRASHED` from `test-commands`, resets the target order book, runs a serialized 22-order `correctness_phase` (including best-price, FIFO, and `ALREADY_FILLED`), then spawns concurrent personas (`market_maker`, `aggressive_taker`, `spammer`, `whale`) with `math/rand/v2` + atomic IDs over a `bot_count`-scaled HTTP/1.1 keep-alive transport and single-probe `HalfOpen` circuit breaker; background Kafka producer uses `Async: false` for real drop accounting. |
| `telemetry-ingester` | Go (`:8083`) | Consumes `bot-telemetry` into a bounded `ReorderBuffer` (`20,000`-slot semaphore, backoff retry, per-partition high-water-mark commits), runs phase-split `ShadowBook` validation keyed by `(contestant_id, test_id)` (`PhaseLoad` skips full matching), computes event-time TPS and bounded HDR histograms, runs synchronous `TimescaleWriter.WriteBatch` (`COPY`) **before** updating `lastSeq`/aggregators and committing offsets, checkpoints liquidity facts & correctness counters to Redis for crash recovery, and serves query-time-deduplicated history APIs. |
| `frontend` | React + TS (`:3000`) | Streamlined UI with 3 core views (`Leaderboard`, `Submit`, `Results`) + `Login`, proxying `/v1/` and `/ws` directly to `control-plane:8080`. |

Supporting infrastructure (3 stores):
- **TimescaleDB (PostgreSQL 16)**: Single relational + time-series store (`contestants`, `submissions` with `artifact_bytes BYTEA`, `tests`, plus compressed hypertables `latency_samples`, `tps_samples`, and `test_summaries`).
- **Redis**: Ephemeral live metrics hashes (`metrics:<contestant_id>`), active contestant set, recovery locks (`lock:recover:<test_id>`), scorer leader lock (`lock:leaderboard_scorer`), atomic Lua rate limiting, and `leaderboard:updates` pub/sub.
- **Kafka (KRaft)**: Durable event backbone with exactly 3 active topics: `build-jobs` (4 partitions), `test-commands` (4 partitions), and `bot-telemetry` (16 partitions).

---

## 3. End-to-End Data Flow

1. **Upload (`POST /v1/submissions`)**: `control-plane` enforces API-key auth and a 5 MB size cap via `io.LimitReader`, checks zip bombs/zip slips for `.zip` uploads, inserts the `submissions` row with `artifact_bytes BYTEA` (`status='pending'`), and publishes `BuildJob` to `build-jobs`.
2. **Build (`build-worker`)**: Reads `filename` and `artifact_bytes` from TimescaleDB, extracts/prepares source, executes a multi-stage build, runs an optional Trivy CVE scan (mandatory when `SANDBOX_STRICT=true`), launches the isolated container on `lob-bench-contestant-isolated`, probes `GET /health`, updates `container_ip`/`container_port`/`status='ready'`, and publishes `CONTAINER_READY` onto `test-commands`.
3. **Test Start (`POST /v1/tests`)**: `control-plane` verifies submission readiness and absence of an active test, inserts a `tests` row (`status='pending'`, `duration_seconds`, `target_ip`, `target_port`), and calls `StateMachine.StartTest` directly. `CASStatus("pending" -> "running")` atomically stamps `started_at` and `last_heartbeat_at`, clears stale Redis metrics (preserving `contestant_name`), arms the duration timer, and emits `DISPATCH_TEST` onto `test-commands`.
4. **Load Generation (`bot-fleet`)**: Consumes `DISPATCH_TEST`, resets the target order book via `POST /reset`, runs the serialized `correctness_phase`, then launches concurrent load personas over a shared `http.Transport` connection pool (`MaxIdleConnsPerHost: 200`), emitting JSON `OrderEvent` records partitioned by `contestant_id` onto `bot-telemetry`.
5. **Ingestion & Validation (`telemetry-ingester`)**: Buffers telemetry in a 100ms `ReorderBuffer` sorted by send-time `SequenceNumber`, pre-seeds concurrent load quotes within each batch while strictly comparing serialized `correctness_phase` events, prunes empty order-book price levels on `CANCEL`, computes sliding/cumulative HDR latency percentiles and sustained TPS, writes raw rows synchronously via `pgx.CopyFrom` in `WriteBatch`, **then** commits Kafka offsets (`CommitMessages`).
6. **Scoring & Fan-Out (`control-plane`)**: One pod acquires Redis lock `lock:leaderboard_scorer` (`SETNX` 450ms TTL) every 500ms, calls `RankEntries` (`MinValidOrders = 100`), caches `leaderboard:cached`, and publishes `leaderboard:updates`. Every `control-plane` pod's `redis_subscriber.go` fans updates out to local `/ws` clients.
7. **Test Completion & Crash Recovery**: On duration expiry or crash, `StopTest` transitions `running -> stopping`, emits `STOP_TEST`, waits `FinalFlushDelay` (1.5s) for in-flight telemetry, computes `final_score` via the unified scorer, and atomically commits `status='completed'`, `ended_at`, and `final_score` via `MarkEnded`. If `control-plane` is killed mid-test, a surviving/restarted pod finds stale rows via Postgres `FindOrphans`, acquires `lock:recover:<test_id>`, probes `http://<target_ip>:<target_port>/health`, and calls `ClaimRecovery` + `RegisterRecoveredTimer` (or `StopTest`/`FailTest`).

---

## 4. The Sandbox Engine

Every contestant sandbox is isolated with defense in depth (`services/build-worker/sandbox.go`):

1. **Network Isolation (`lob-bench-contestant-isolated`, `internal: true`)**: No internet egress and no path to Kafka, Redis, or TimescaleDB. `control-plane`, `build-worker`, and `bot-fleet` are dual-homed so they reach contestant endpoints while contestants cannot reach platform stores.
2. **Tightened Seccomp (`infra/docker/contestant/seccomp/contestant-profile.json`)**: Default-deny (`SCMP_ACT_ERRNO`) profile excluding `mount`, `umount`, `umount2`, `pivot_root`, `chroot`, `unshare`, `capset`, `fsmount`, `fsopen`, `move_mount`, `fsconfig`, `fspick`, and `io_uring_*`, loaded fail-closed.
3. **Privilege & Filesystem Locks**: `CapDrop: ["ALL"]`, `no-new-privileges:true`, unprivileged `65534:65534` UID/GID, read-only rootfs, and a size-capped `noexec,nosuid` `/tmp` tmpfs.
4. **Compute & PID Caps**: Bounded memory/swap (`SANDBOX_MEMORY_LIMIT`), CPU quota + pinned cores (`SANDBOX_CPU_CORES`), and `PidsLimit: 50`.
5. **Runtime Health & Resource Watch**: `ContainerManager.MonitorHealth` detects exited containers and emits `CONTAINER_CRASHED` to `test-commands` so both `control-plane` and `bot-fleet` stop immediately.

---

## 5. Bot Fleet & Latency Measurement

Bot-fleet (`services/bot-fleet`) measures HTTP round-trip latency (`(acked_ns - sent_ns) / 1000`) immediately outside the sandbox using four personas:
- `market_maker` (40%): quotes two-sided spreads around a drifting mid and cancels stale quotes.
- `aggressive_taker` (30%): crosses the book with marketable buys and sells.
- `spammer` (20%): submits deep resting limits followed by immediate cancels.
- `whale` (10%): submits large sweeps to test multi-level matching.

All bots share one HTTP/1.1 connection pool (`bots/http_client.go`), guarded by a rolling-window `CircuitBreaker` (`minTraffic=20`, `openCooldown=5s`), and emit live Prometheus gauges/counters (`bot_fleet_orders_sent_total`, `bot_fleet_order_latency_microseconds`, `bot_fleet_kafka_events_dropped_total`, `bot_fleet_circuit_breaker_state`).

---

## 6. Telemetry Durability, ShadowBook & Scoring

- **At-least-once strict durability & backpressure**: `ReorderBuffer` enforces a `20,000`-slot semaphore, retries failed `TimescaleWriter.WriteBatch` (`COPY`) calls with exponential backoff (`100ms`–`2s`), and commits only the highest offset per `(topic, partition)` after success. `Pipeline.ProcessBatch` deduplicates serialized `PhaseCorrectness` replays via `lastSeq` (never dropping out-of-order `PhaseLoad` tail latency or timeouts), writes before mutating aggregators, and rolls back correctness-phase books on write failure.
- **Mid-test crash recovery**: `Pipeline` checkpoints `ShadowBook` bounds/new prices (`shadow:facts:<testID>`, `shadow:prices:<testID>`, 1h TTL) and `test_id`/`correctness_total`/`total_orders`/`valid_orders` inside `metrics:<contestantID>`, hydrating them on restart so post-crash `PhaseLoad` fills preserve both `correctness_rate = 1.0` and `MinValidOrders` eligibility.
- **Event-time TPS & phase-split matching**: `TPSCounter.RecordAt` buckets orders by event timestamp (`evNs / 1e9`) so backlog drains never spike TPS; `PhaseLoad` skips full `OrderBook.ProcessOrder` matching, keeping ingester RSS at `15–60 MiB`.
- **Query-time deduplication**: Historical endpoints in `services/telemetry-ingester/api/` wrap `latency_samples` queries in `WITH deduped AS (SELECT DISTINCT ON (sent_at_ns, bot_id, order_id) ...)` CTEs so at-least-once `COPY` replays never skew percentiles or counts.
- **Composite Scoring Formula**:
  ```
  composite_score = 0.40 * norm(tps)
                  + 0.40 * (1 - norm(p99))
                  + 0.20 * correctness_rate
  ```
  Scaled `0..100`, with contestants below `MinValidOrders = 100` marked disqualified (`score = 0`) and sorted last.

---

## 7. Data Stores (3 Stores)

| Store | Role | Why |
|---|---|---|
| **TimescaleDB (Postgres 16)** | Contestants, submissions (`artifact_bytes BYTEA`), tests state machine, plus hypertables `latency_samples`, `tps_samples`, and `test_summaries`. | Eliminates separate Postgres + MinIO services while supporting ACID state transitions and compressed time-series COPY writes. |
| **Redis** | Live `metrics:<id>` hashes, active contestant set, `lock:recover:<test_id>`, `lock:leaderboard_scorer`, Lua rate limiters, and `leaderboard:updates` pub/sub. | Sub-millisecond live read/write path and stateless WebSocket fan-out across `control-plane` pods. |
| **Kafka (KRaft)** | 3 JSON topics: `build-jobs` (4p), `test-commands` (4p), `bot-telemetry` (16p). | Durable partitioned streaming with explicit post-persist offset commits and crash replay. |

---

## 8. Measured Benchmarks & Verification

Verified against the live Docker Compose stack (7/7 tests `completed`, 0 timeouts, 0 load-phase hard violations across 1,731,626 total orders) on `fast-orderbook.cpp` (`epoll` reactor + `keep-alive` + `int64_t` cents + O(1) cancel + bounded 100k `filledOrderRing`), `sample-orderbook.cpp`, `slow-orderbook.cpp`, and `buggy-orderbook.cpp`:

1. **4-Contestant Comparison (30s, 10 bots each)**:
   - **Alice (`fast`)**: Score `100.00` | `2,084.4` event TPS | `P50 359 µs` | `P99 1,450 µs` | `100.0%` correct (`22/22`, `62,548` orders)
   - **Bob (`sample`)**: Score `60.85` | `1,394.6` event TPS | `P50 873 µs` | `P99 2,840 µs` | `100.0%` correct (`22/22`, `41,847` orders)
   - **Dave (`buggy`)**: Score `58.80` | `1,359.1` event TPS | `P50 912 µs` | `P99 2,850 µs` | `54.5%` correct (`12/22`, `40,770` orders — penalized by serialized `correctness_phase`)
   - **Carol (`slow`)**: Score `20.00` | `855.9` event TPS | `P50 2,789 µs` | `P99 5,036 µs` | `100.0%` correct (`22/22`, `25,680` orders)
2. **200-Bot / 60s Stress Run (`fast-orderbook.cpp`)**:
   - `1,158,298` stress orders delivered (`1,623,329` cumulative partition offset on p13), `19,300.9` event-time TPS (`18,526.3` wall TPS), `P50 1,320 µs`, `P90 3,528 µs`, `P99 8,612 µs` (full tail retained after scoping `lastSeq` dedup to `PhaseCorrectness`), `100.0%` (`22/22`) correctness, `0` hard violations, `0` timeouts, Kafka lag `0` across all active partitions.
   - Memory footprint: `telemetry-ingester` **`13.11 MiB` idle** (down from `1.529 GiB` idle), `control-plane` `9.56 MiB`, `bot-fleet` `17.79 MiB`, `timescaledb` `1.187 GiB`.
3. **Chaos & Security (`chaos-experiments.sh`, `container_escape_test.sh`, `pentest.sh`)**:
   - `docker kill lob-bench-control-plane` mid-test (90s) recovered via guarded `ClaimRecovery` + direct sandbox `/health` probe and finished `completed` with `final_score=100.00` (`202,485` orders, `22/22` correct).
   - `docker kill lob-bench-telemetry-ingester` mid-test (45s) hydrated `ShadowBook` liquidity facts plus correctness and `total_orders`/`valid_orders` checkpoints from Redis, replayed uncommitted Kafka offsets cleanly to `lag=0`, and finished `completed` with `final_score=100.00` (`199,998` orders, `22/22` correct, `0` hard violations — fixing the prior `100 → 80` drop).
   - Sandbox egress blocked, rootfs read-only, privileged mount denied by seccomp/`cap-drop=ALL`, and HTTP auth/validation checks (`401`/`404`/`400`) enforced.

---

## 9. Architecture Decision Records

1. **Collapse control services into `control-plane`**: Merging `submission-api`, `orchestrator`, and `leaderboard-api` removed cross-service `START_TEST` Kafka races and unified 3 competing scorers into `control-plane/scorer`.
2. **Consolidate to 3 data stores**: TimescaleDB (Postgres 16) holds both relational state and telemetry hypertables, with capped 5 MB submission bytes stored in `BYTEA`, removing standalone Postgres and MinIO ops overhead.
3. **Commit Kafka offsets after synchronous `CopyFrom`**: Closing the async channel gap makes at-least-once guarantees hold even under `SIGKILL`, paired with query-time `DISTINCT ON` deduplication.
4. **Separate serialized correctness from concurrent load**: Deterministic exact checking on a serialized starter stream prevents concurrency toleration bands from allowing fake fills.
5. **Dual-homed internal network + fail-closed seccomp**: Contestant containers stay completely isolated from data stores while remaining probeable by `control-plane`, `build-worker`, and `bot-fleet`.

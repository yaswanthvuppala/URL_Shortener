# URL Shortener Performance & Load Benchmark Scorecard

Use this scorecard to record the **Go `net/http` (`http.ServeMux`)** baseline before migrating to **Gin**, and then fill in the **Gin Migration** columns under identical load parameters for an apples-to-apples comparison.

---

## 1. Environment & Architecture Baseline

| Parameter | SQLite Baseline (`results/20261213-183221`) | PostgreSQL Baseline (`results/20261213-185023`) | Gin Migration |
| :--- | :--- | :--- | :--- |
| **Date / Run ID** | `2026-12-13` / `results/20261213-183221` | `2026-12-13` / `results/20261213-185023` | `YYYY-MM-DD` / `<run-id>` |
| **Host Hardware & OS** | `AMD Ryzen 5 5600H (6C/12T), 15.34 GB RAM, Windows 11` | `same` | `<same>` |
| **Go Version & k6** | `go1.27.1` / `k6 v2.4.0` | `go1.27.1` / `k6 v2.4.0` | `<version>` |
| **Router & Middleware** | `http.ServeMux` (`CORS -> Logger -> Recoverer`) | `http.ServeMux` (`CORS -> Logger -> Recoverer`) | `gin.Engine` (`...`) |
| **Database Engine & Driver** | `SQLite` (`modernc.org/sqlite`) | `PostgreSQL 17` (`jackc/pgx/v5/stdlib`) | `<same>` |
| **DB Connection Pool** | `MaxOpen=25`, `MaxIdle=10`, `Life=5m` | `MaxOpen=25`, `MaxIdle=25`, `Life=5m`, `Idle=2m` | `<same>` |
| **Redis Client & Pool** | `go-redis/v9` (`10 * GOMAXPROCS`, `300ms` timeout) | `go-redis/v9` (`10 * GOMAXPROCS`, `300ms` timeout) | `<same>` |
| **Singleflight / Stampede Guard** | None | `golang.org/x/sync/singleflight` (miss dedup) | `<same>` |
| **Click Tracking Path** | **Synchronous** `UPDATE` on every hit & miss | **Async** buffered + Redis `INCRBY` + 5s `UNNEST` flush | `<same>` |
| **Rate Limiter** | None | None | `<Algorithm & Limits>` |

---

## 2. Exact Pre-Test Setup & Execution Commands

### A. Start Stack with Opt-in `pprof` Profiling

**Option 1 — Local Go binary + Docker Postgres & Redis:**
*(Note: `docker-compose.yml` maps Postgres to host port `5434` by default to avoid conflicting with a local Windows Postgres service on `5432`; inside Docker Compose the `app` container uses `postgres:5432`.)*
```powershell
docker compose up -d --wait postgres redis
$env:ENABLE_PPROF = "true"
$env:PPROF_ADDR = "127.0.0.1:6060"
$env:PORT = "8000"
$env:BASE_URL = "http://localhost:8000"
$env:DATABASE_URL = "postgres://postgres:postgres@localhost:5434/url_shortener?sslmode=disable"
$env:REDIS_URL = "redis://localhost:6379"
go run ./cmd/server
```

**Option 2 — Full Docker Compose stack:**
```powershell
docker compose up --build -d
```
*(To enable `pprof` inside Docker, pass `ENABLE_PPROF=true` and `PPROF_ADDR=0.0.0.0:6060` with port `6060:6060` exposed in `docker-compose.yml`.)*

### B. Seed Cold Codes & Flush Redis Between Runs

**Seed 5,000 cold URLs directly into the DB (bypasses Redis — for local DB / Postgres):**
```powershell
go run ./benchmarks/seed_cold.go -count 5000 -mode db
```

**Or seed via `POST /shorten` (works inside Docker volumes) then flush Redis:**
```powershell
go run ./benchmarks/seed_cold.go -count 5000 -mode http -base-url http://localhost:8000
docker compose exec -T redis redis-cli FLUSHDB
```

### C. Run Full Orchestrated Benchmark (PowerShell)

Captures per-scenario JSON summaries, Redis `INFO stats` hit/miss deltas, `docker stats`, and `pprof` profiles into `benchmarks/results/<timestamp>/`:
```powershell
.\benchmarks\run_bench.ps1 -Scenario all -ColdCount 5000 -CaptureDockerStats -CapturePprof
```

### D. Raw k6 CLI Commands (Standalone)

If `k6` is installed locally:
```powershell
# Scenario A: Hot-path redirects (307, redirects disabled)
k6 run -e SCENARIO=hot -e HOT_VUS=50 -e HOT_DURATION=30s -e SUMMARY_FILE=benchmarks/results/hot.json benchmarks/loadtest.js

# Scenario B: Cold-path cache misses (flush Redis first!)
docker compose exec -T redis redis-cli FLUSHDB
k6 run -e SCENARIO=cold -e COLD_VUS=20 -e COLD_ITERATIONS=5000 -e SUMMARY_FILE=benchmarks/results/cold.json benchmarks/loadtest.js

# Scenario C: Write throughput (POST /shorten)
k6 run -e SCENARIO=write -e WRITE_VUS=20 -e WRITE_DURATION=30s -e SUMMARY_FILE=benchmarks/results/write.json benchmarks/loadtest.js

# Scenario D: Rate-limit burst (enable once rate-limiter middleware is implemented)
k6 run -e SCENARIO=ratelimit -e RATELIMIT_VUS=50 -e RATELIMIT_DURATION=10s benchmarks/loadtest.js
```

If running via **`grafana/k6` Docker container** on Windows:
```powershell
docker run --rm --add-host=host.docker.internal:host-gateway `
  -v "${PWD}/benchmarks:/benchmarks" -w /benchmarks `
  grafana/k6 run -e BASE_URL=http://host.docker.internal:8000 -e SCENARIO=hot /benchmarks/loadtest.js
```

### E. Capture Go `pprof` & `docker stats` Manually

```powershell
# Record Redis stats before & after a scenario run
docker compose exec -T redis redis-cli INFO stats | Select-String "keyspace_hits|keyspace_misses"

# Capture 15s CPU profile & heap snapshot while load is running
go tool pprof -proto -output benchmarks/results/cpu.pb.gz http://127.0.0.1:6060/debug/pprof/profile?seconds=15
go tool pprof -proto -output benchmarks/results/heap.pb.gz http://127.0.0.1:6060/debug/pprof/heap

# Inspect top CPU & allocation hotspots
go tool pprof -top -cum benchmarks/results/cpu.pb.gz
go tool pprof -top -alloc_space benchmarks/results/heap.pb.gz

# Snapshot container resource usage
docker stats --no-stream
```

---

## 3. Scenario Results Scorecard

### Scenario A — Hot-Path Redirects (`GET /{short_code}` -> `307`, Warm Redis)
*Config: `50` VUs, `30s`, `50` pre-warmed keys, `redirects: 0`*

| Metric | SQLite (`net/http`) | PostgreSQL + Async Clicks (`net/http`) | Gin Migration |
| :--- | :--- | :--- | :--- |
| **Sustained RPS (`http_reqs`)** | `4,046.30 req/s` | **`6,826.51 req/s`** (`+68.7%`) | |
| **Total Requests** | `125,206` (`125,105` test) | **`207,375`** (`207,274` test) | |
| **Error Rate (`hot_redirect_errors`)** | `0.000%` | **`0.000%`** (`0` failed) | |
| **p50 Latency (`med`)** | `8.46 ms` | **`5.60 ms`** | |
| **p95 Latency (`p(95)`)** | `26.90 ms` | **`14.02 ms`** | |
| **p99 Latency (`p(99)`)** | `67.41 ms` | **`22.52 ms`** | |
| **Max Latency (`max`)** | `525.30 ms` | **`163.51 ms`** | |

---

### Scenario B — Cold-Path / Cache Miss (`GET /{short_code}` -> `307`, DB Fallback + `SET`)
*Config: `20` VUs, `5,000` unique uncached iterations (`shared-iterations`), Redis flushed pre-run*

| Metric | SQLite (`net/http`) | PostgreSQL + Singleflight (`net/http`) | Gin Migration |
| :--- | :--- | :--- | :--- |
| **Sustained RPS (`http_reqs`)** | `2,293.49 req/s` (`2.18s`) | **`1,842.15 req/s`** (`2.71s`, `0` errors) | |
| **Total Requests** | `5,001` | **`5,001`** (`5,000` test + `1` health) | |
| **Error Rate (`cold_redirect_errors`)** | `3.200%` (`160` `500`s) | **`0.000%`** (`0` failed) | |
| **p50 Latency (`med`)** | `6.19 ms` | **`9.07 ms`** | |
| **p95 Latency (`p(95)`)** | `21.80 ms` | **`19.11 ms`** | |
| **p99 Latency (`p(99)`)** | `39.98 ms` | **`27.28 ms`** | |
| **Max Latency (`max`)** | `101.26 ms` | **`198.45 ms`** | |

---

### Scenario C — Write Throughput (`POST /shorten` -> `201 Created`)
*Config: `20` VUs, `30s`, unique `long_url` payloads*

| Metric | SQLite (`net/http`) | PostgreSQL + `pgx/v5` (`net/http`) | Gin Migration |
| :--- | :--- | :--- | :--- |
| **Sustained RPS (`http_reqs`)** | `542.76 req/s` (`500` fast-fail) | **`1,029.65 req/s`** (`201` OK) | |
| **Total Requests** | `16,320` (`447` `201`, `15,872` `500`) | **`30,948`** (`30,947` `201`, `0` `500`) | |
| **Error Rate (`write_shorten_errors`)** | `97.261%` (`SQLITE_BUSY`) | **`0.000%`** (`0` failed) | |
| **p50 Latency (`med`)** | `33.44 ms` | **`16.59 ms`** | |
| **p95 Latency (`p(95)`)** | `68.11 ms` | **`33.30 ms`** | |
| **p99 Latency (`p(99)`)** | `93.60 ms` | **`48.28 ms`** | |
| **Max Latency (`max`)** | `221.88 ms` | **`199.58 ms`** | |

---

### Scenario D — Rate-Limit Enforcement (`429 Too Many Requests`)
*Config: `50` VUs, `10s` burst on `POST /shorten` (N/A on unmodified baseline until limiter is added)*

| Metric | `net/http` Baseline | Gin + Limiter | Notes |
| :--- | :--- | :--- | :--- |
| **Configured Limit** | `None` | `<e.g. 60 req/min/IP>` | Not implemented in baseline |
| **`429` Response Ratio** | `0% (not run)` | | |
| **`Retry-After` Header Present %** | `N/A` | | |
| **`5xx` Errors During Burst** | `N/A` | | Must be `0` |

---

## 4. Cache Hit Ratio & Resource Telemetry

### Redis Cache Hit Ratio (from `INFO stats` deltas)

$$\text{Cache Hit Ratio} = \frac{\Delta \text{keyspace\_hits}}{\Delta \text{keyspace\_hits} + \Delta \text{keyspace\_misses}} \times 100\%$$

| Scenario | SQLite Run (`hits` / `misses`) | PostgreSQL Run (`hits` / `misses`) | Gin Migration |
| :--- | :--- | :--- | :--- |
| **Scenario A (Hot)** | `125,155` / `0` (`100.00%`) | `207,674` / `0` (`100.00%`) | |
| **Scenario B (Cold)** | `0` / `5,000` (`0.00%`) | `3,392` (`GETDEL` drain) / `10,000` (`25.33%` total lookups; `100%` miss on URL keys) | |

### Resource Usage & `pprof` Hotspots

| Metric | SQLite (`net/http`) | PostgreSQL + Async Clicks (`net/http`) | Gin Migration |
| :--- | :--- | :--- | :--- |
| **App CPU Time (host process)** | `229.05s` | **`91.00s`** (`-60.3%` CPU time!) | |
| **App Memory (host `Get-Process`)** | `86.96 MB` WS / `75.23 MB` Private | `87.57 MB` WS / `70.97 MB` Private | |
| **Redis Peak CPU % / Mem (`docker stats`)** | `32.77%` CPU / `17.68 MiB` RSS | `51.19%` CPU / `22.17 MiB` RSS | |
| **Postgres Peak CPU % / Mem (`docker stats`)** | `N/A` | Hot: `0.02%–11.52%` / `26.29 MiB`; Write: `141.34%` / `69.56 MiB` | |
| **Top CPU Hotspot (`pprof` `-cum`)** | `sqlite3VdbeExec` (`57.52%` hot, `76.03%` write) | `runtime.cgocall` / WinSock `FD.execIO` (`44.67%` hot), zero DB hotspot on redirects | |
| **Top Heap / Alloc Hotspot (`pprof`)** | Hot: `680.74 MB`; Write: `1,232.09 MB` | Hot: `797.76 MB` (`net/http.(*conn).readRequest` `35.48%`, HTTP header parsing) | |
| **Click Persistence Integrity** | Lost updates (`IncrementClicks` ignored errors) | **`212,324 / 212,324` clicks persisted (`100%` exact)** | |

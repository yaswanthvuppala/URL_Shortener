# Production URL Shortener API (Go Standard Library)

A high-performance URL Shortener API built with **Go Standard Library HTTP (`net/http` `http.ServeMux`)**, **PostgreSQL** (`jackc/pgx/v5`) with SQLite compatibility (`modernc.org/sqlite`), **Redis** caching & async click aggregation (`go-redis/v9`), and **`singleflight`** cache-miss protection.

This service maps long URLs to cryptographically random 6-character Base62 codes, serves low-latency `307` redirects without DB write contention on the hot path, and persists click analytics in batches.

---

## 🚀 Live Demo

- **Live Application**: [https://url-shortner-lov1.onrender.com/](https://url-shortner-lov1.onrender.com/)

---

## Architecture & Design Highlights

- **Pure Go Standard Library Router (`net/http`)**:
  - Uses Go 1.22+ native routing in `http.ServeMux` (`GET /`, `POST /shorten`, `GET /{short_code}`, `GET /analytics/{short_code}`, `GET /health`, `GET /docs`).
  - Middleware chain: `CORS -> Logger -> Recoverer`, plus graceful `SIGINT`/`SIGTERM` shutdown.
- **Embedded Static Assets (`embed.FS`)**:
  - The single-page frontend web UI (`static/index.html`) is compiled directly into the binary at build time.
- **Database Layer (`database/sql` + `jackc/pgx/v5/stdlib`)**:
  - Direct parameterized SQL queries without ORMs.
  - PostgreSQL (`pgx` stdlib driver) as the primary datastore with tuned connection pooling (`MaxOpenConns=25`, `MaxIdleConns=25`, `ConnMaxLifetime=5m`, `ConnMaxIdleTime=2m`).
  - Backward-compatible CGO-free SQLite (`modernc.org/sqlite`) support when `DATABASE_URL=sqlite:///...` is configured.
  - Automatic table creation on startup.
- **Resilient Caching & Stampede Protection (`go-redis/v9` + `singleflight`)**:
  - Write-through cache (`24h` TTL) on `POST /shorten` and cache-aside on `GET /{short_code}`.
  - Cache-miss DB fallbacks are wrapped in `golang.org/x/sync/singleflight` (with `context.WithoutCancel`) so concurrent misses for the same key trigger only one DB query.
  - **Graceful Degradation**: If Redis is unreachable, the service falls back to the database without dropping requests.
- **Decoupled Async Click Tracking**:
  - `GET /{short_code}` records clicks non-blockingly in memory, pipelines `INCRBY clicks:<short_code>` to Redis every `50ms`, and drains deltas atomically (`SCAN` + `GETDEL`) into PostgreSQL via a single `UNNEST` batch `UPDATE` every `5s` (and on graceful shutdown).
  - `GET /analytics/{short_code}` combines persisted DB clicks with unflushed in-memory and Redis deltas for real-time accuracy.
- **Cryptographically Secure Short Codes (`crypto/rand`)**:
  - Uses `crypto/rand` with rejection sampling across `[a-zA-Z0-9]` to prevent predictability and modulo bias.

---

## Database Schema (`url_mappings`)

| Column Name | PostgreSQL Type | Constraints | Description |
| :--- | :--- | :--- | :--- |
| `id` | `BIGSERIAL` | `PRIMARY KEY` | Unique autoincrement ID |
| `short_code` | `VARCHAR(16)` | `UNIQUE NOT NULL` | Unique Base62 short code (auto-indexed) |
| `long_url` | `TEXT` | `NOT NULL` | Target destination URL |
| `clicks` | `BIGINT` | `NOT NULL DEFAULT 0` | Total persisted redirection click count |
| `created_at` | `TIMESTAMPTZ` | `NOT NULL DEFAULT NOW()` | Record creation timestamp (UTC) |

---

## Prerequisites

- **Go 1.24+** (`go.mod` targets `1.27.1`)
- **Docker & Docker Compose** (for PostgreSQL 17 and Redis)
- **Grafana k6** (optional, for load benchmarking)

---

## Quickstart

### 1. Run with Docker Compose (Recommended)

Starts `postgres` (`postgres:17-alpine`), `redis` (`redis:alpine`), and the Go `app` service:

```powershell
docker compose up --build -d
```

The server listens on `http://localhost:8000` (and Postgres is exposed on host port `5434` by default via `POSTGRES_PORT` to avoid conflicting with local Postgres installations on `5432`).

### 2. Run Locally Against Docker Postgres & Redis

```powershell
# Start database and cache containers
docker compose up -d --wait postgres redis

# Point local app to Docker Postgres (port 5434) and Redis (port 6379)
$env:DATABASE_URL = "postgres://postgres:postgres@localhost:5434/url_shortener?sslmode=disable"
$env:REDIS_URL = "redis://localhost:6379"
go run ./cmd/server
```

Or build a standalone binary:

```powershell
go build -o bin/server.exe ./cmd/server
./bin/server.exe
```

### 3. Environment Variables

See [`.env.example`](.env.example) for a starter configuration (`.env` is loaded automatically on startup if present).

| Variable | Description | Default |
| :--- | :--- | :--- |
| `PORT` | Listening HTTP port | `8000` |
| `BASE_URL` | Base prefix for generated short URLs | `http://localhost:8000` |
| `DATABASE_URL` | PostgreSQL or SQLite DSN | `postgresql://postgres:postgres@localhost:5432/url_shortener?sslmode=disable` |
| `REDIS_URL` | Redis connection URL | `redis://localhost:6379` |
| `REDIS_ADDR` | Optional host:port fallback when `REDIS_URL` is unset | — |
| `ENABLE_PPROF` | Enable isolated `net/http/pprof` debug server (`true`/`false`) | `false` |
| `PPROF_ADDR` | Listen address when `ENABLE_PPROF=true` | `127.0.0.1:6060` |

---

## API Endpoints

### 1. Web UI
- **Endpoint**: `GET /`
- **Description**: Serves the embedded HTML/CSS/JS frontend application.

### 2. Shorten URL
- **Endpoint**: `POST /shorten`
- **Request Body**:
  ```json
  {
    "long_url": "https://go.dev"
  }
  ```
- **Response** (`201 Created`):
  ```json
  {
    "short_url": "http://localhost:8000/aB3xD2"
  }
  ```

### 3. Redirection
- **Endpoint**: `GET /{short_code}`
- **Response**: `307 Temporary Redirect` to the original long URL with asynchronous click tracking.

### 4. Click Analytics
- **Endpoint**: `GET /analytics/{short_code}`
- **Response** (`200 OK`):
  ```json
  {
    "short_code": "aB3xD2",
    "long_url": "https://go.dev",
    "clicks": 42,
    "created_at": "2026-11-13T16:20:00Z"
  }
  ```

### 5. Health Check
- **Endpoint**: `GET /health`
- **Response** (`200 OK`):
  ```json
  {
    "status": "healthy"
  }
  ```

---

## Running Automated Tests

Run the unit test suite across all packages:

```powershell
go test -v ./...
```

---

## Load Benchmarking & Baseline Metrics

The `benchmarks/` directory contains a multi-scenario k6 suite ([`benchmarks/loadtest.js`](benchmarks/loadtest.js)), a cold-code seeder ([`benchmarks/seed_cold.go`](benchmarks/seed_cold.go)), an automated PowerShell runner ([`benchmarks/run_bench.ps1`](benchmarks/run_bench.ps1)), and the full scorecard ([`benchmarks/BENCHMARKS.md`](benchmarks/BENCHMARKS.md)).

```powershell
.\benchmarks\run_bench.ps1 -Scenario all -ColdCount 5000 -CaptureDockerStats -CapturePprof
```

Latest baseline (`net/http` + PostgreSQL 17 `pgx/v5` + Redis + async clicks, `k6 v2.4.0` on Windows 11, Ryzen 5 5600H):

- **Hot Redirects (`GET /{short_code}`, 50 VUs, 30s)**: `6,826.51 req/s`, `0.000%` errors, `p50=5.60ms`, `p95=14.02ms`, `p99=22.52ms`
- **Cold Redirects (`GET /{short_code}`, 20 VUs, 5,000 uncached)**: `1,842.15 req/s`, `0.000%` errors, `p50=9.07ms`, `p95=19.11ms`, `p99=27.28ms`
- **Write Throughput (`POST /shorten`, 20 VUs, 30s)**: `1,029.65 req/s`, `0.000%` errors, `p50=16.59ms`, `p95=33.30ms`, `p99=48.28ms`

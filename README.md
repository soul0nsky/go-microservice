# go-microservice

REST service for users written in Go: CRUD on `/api/users`, background goroutines
for audit, notifications and errors, a write rate limiter (1000 req/s, burst 5000),
Prometheus metrics, and an S3 (MinIO) integration. Everything runs with Docker Compose.

## Requirements

- Docker with Compose v2.
- Internet access to Docker Hub and proxy.golang.org: MinIO is built from source
  (no ready-made MinIO server image is available, see `docs/adr/ADR-002`).
- linux/arm64 and linux/amd64 both work.

## Run

```bash
docker compose up -d --build --wait
docker compose ps        # app, minio, prometheus: (healthy)
```

The first start takes 1-2 minutes because of the MinIO build. No `.env` file is
needed: every setting has a default (see `.env.example`).

| Service | Port | What |
|---|---|---|
| app | 8080 | HTTP API, `/healthz`, `/readyz`, `/metrics` |
| minio | 9000, 9001 | S3 API and web console (learning credentials from `.env.example`) |
| prometheus | 9090 | metrics UI, scrapes `app:8080` every second |

## API

| Method | Path | Success | Errors |
|---|---|---|---|
| GET | `/api/users` | 200, JSON array | |
| POST | `/api/users` | 201 + `Location` | 400 invalid JSON or email, 429 |
| GET | `/api/users/{id}` | 200 | 400 `invalid_id`, 404 |
| PUT | `/api/users/{id}` | 200 | 400, 404, 429 |
| DELETE | `/api/users/{id}` | 204 | 400, 404, 429 |
| POST | `/api/users/export` | 201 `{"bucket","key","count"}` | 429, 503 when S3 is down |

```bash
curl -s -X POST -H 'Content-Type: application/json' \
  -d '{"name":"Ivan Petrov","email":"ivan@example.com"}' localhost:8080/api/users
curl -s localhost:8080/api/users
curl -s localhost:8080/api/users/1
curl -s -X PUT -H 'Content-Type: application/json' \
  -d '{"name":"Ivan P.","email":"ivan@example.com"}' localhost:8080/api/users/1
curl -s -i -X DELETE localhost:8080/api/users/1
curl -s -X POST localhost:8080/api/users/export
```

Smoke checks: `scripts/smoke.sh crud` and `scripts/smoke.sh negative` (exit code 0 = all good).

Every write is published to the audit and notification workers; audit events are
written to MinIO in JSONL batches (`audit/YYYY/MM/DD/HHMMSS-<seq>.jsonl`, 100 events
or every 5 s). Errors (5xx, S3 failures) go to the error worker.

## Metrics

`curl localhost:8080/metrics`. Main series: `http_requests_total{method,route,code}`,
`http_request_duration_seconds{method,route}`, `http_rate_limited_total`,
`worker_events_total{worker,result}`, `worker_queue_length{worker}`, `s3_operations_total{op,result}`.

Prometheus queries (http://localhost:9090):

```text
sum(rate(http_requests_total{route="/api/users",method="GET"}[15s]))
histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket{route="/api/users",method="GET"}[15s])))
sum by (code) (rate(http_requests_total{code=~"4..|5.."}[15s]))
```

## Load test

```bash
scripts/seed.sh                      # 10 users
docker compose run --rm wrk wrk -t12 -c500 -d60s http://localhost:8080/api/users
```

The `wrk` container shares the network namespace of `app`, so `localhost:8080` is
the service itself. From the macOS host the Docker Desktop port proxy becomes the
bottleneck (about 40k req/s and 12 ms); from inside the service network the result
is about 300k req/s and 3.1-3.2 ms average latency (Apple M4 Pro, Docker Desktop, 12 CPUs).

Rate limiter check (only POST/PUT/DELETE are limited, see `docs/adr/ADR-003`):

```bash
docker compose run --rm wrk wrk -t2 -c10 -d15s -s /scripts/post.lua http://localhost:8080/api/users
curl -s localhost:8080/metrics | grep -E '^http_rate_limited_total|code="201",method="POST"'
```

The store is in memory: after the POST run reset it with `docker compose restart app`.

## Configuration

| Variable | Default |
|---|---|
| `HTTP_ADDR` | `:8080` |
| `RATE_LIMIT_RPS` / `RATE_LIMIT_BURST` | `1000` / `5000` |
| `S3_ENDPOINT` / `S3_BUCKET` / `S3_USE_SSL` | `minio:9000` / `users-audit` / `false` |
| `MINIO_ROOT_USER` / `MINIO_ROOT_PASSWORD` | `minioadmin` / `minioadmin` (also used as S3 keys) |
| `AUDIT_BATCH_SIZE` / `AUDIT_FLUSH_INTERVAL` | `100` / `5s` |
| `LOG_LEVEL` / `SHUTDOWN_TIMEOUT` | `info` / `10s` |

## Fallback for S3

If proxy.golang.org is unreachable and MinIO cannot be built, replace the `minio`
service with `chrislusf/seaweedfs:4.55` (`weed mini -dir=/data`, S3 on port 8333,
keys in `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY`) and set `S3_ENDPOINT=s3:8333`.
The service code does not change.

## Stop

```bash
docker compose down        # MinIO data stays in the volume
docker compose down -v     # remove the data too
```

## Layout

```text
main.go            wiring, graceful shutdown
handlers/          router, users CRUD, export
services/          user store, event workers, S3 integration
metrics/           Prometheus registry and middleware
models/            User and input validation
utils/             config, logger, limiter, recover
deploy/            MinIO, wrk and Prometheus configs
scripts/           smoke, seed, POST load script, archive
docs/adr/          architecture decisions
```

Tests: `go test -race ./...`.

# go-microservice

REST service for users written in Go, with Prometheus metrics, an S3 (MinIO)
integration and a Docker Compose setup.

## Run

```bash
docker compose up -d --build
```

Needs Docker Compose v2. The first start takes 1-2 minutes: MinIO is built from
source. No `.env` file is required, all settings have defaults
(see `.env.example`).

| Service | Port | What |
|---|---|---|
| app | 8080 | HTTP API, `/healthz`, `/readyz`, `/metrics` |
| minio | 9000, 9001 | S3 API and web console |
| prometheus | 9090 | metrics UI |

The full description (API, load test, report notes) is added later.

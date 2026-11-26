# ADR-002 — S3-хранилище: MinIO из исходников

Статус: принято (2026-11-26).

## Решение
1. Готовых образов MinIO-сервера на 2026-11-26 нет (Docker Hub `denied`, Quay `no such manifest`, Chainguard 403,
   dl.min.io 410). Сервис `minio` в compose собирается из `deploy/minio/Dockerfile`: `golang:1.26-alpine` →
   `go install github.com/minio/minio@RELEASE.2025-10-15T17-29-55Z` → `alpine:3.22`, uid 10001, том `/data`,
   `HEALTHCHECK wget /minio/health/live`, `server /data --console-address :9001`.
   Сборка без кэша: arm64 59 с, amd64 эмуляцией 110 с; образ 154 MB.
2. Сервис `app` ждёт `minio: condition: service_healthy`; бакет создаётся при старте с повтором и backoff
   (250 мс ×2, потолок 5 с) до успеха. Без S3 CRUD работает, экспорт отвечает 503.
3. Интеграция: воркер аудита пишет батчи JSONL в `audit/YYYY/MM/DD/HHMMSS-<seq>.jsonl` (по размеру батча или по таймеру,
   3 попытки); `POST /api/users/export` пишет снимок пользователей в `exports/users-<время>-<4 hex>.json` и отвечает 201
   с ключом объекта.
4. Креды — учебные значения по умолчанию в compose (`${MINIO_ROOT_USER:-minioadmin}`); `.env` в репозиторий не входит,
   рядом `.env.example`.

## Отклонённые варианты
| Вариант | Почему нет |
|---|---|
| Готовые образы MinIO | недоступны |
| `git clone` + `go build` | не нужен: `go install` с тегом работает |
| SeaweedFS 4.55 | работает тем же кодом, но образ 1.06 GB и в задании назван MinIO; запасной вариант |
| Yandex Object Storage | нужны настоящие креды, проверяющий не поднимет без них |

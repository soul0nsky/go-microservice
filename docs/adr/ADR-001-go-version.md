# ADR-001 — Версия Go, зависимости, образ

Статус: принято (2026-11-26).

## Решение
1. `go.mod`: `module go-microservice`, `go 1.26.0`. Зависимости: gorilla/mux v1.8.1, prometheus/client_golang v1.25.0,
   minio-go/v7 v7.4.1, golang.org/x/time v0.16.0; тесты — stdlib `testing` + `httptest`.
   Требование «Go 1.22+» выполняется. Свежие client_golang, minio-go и x/time сами требуют go ≥ 1.26.0.
2. Dockerfile: `golang:1.26-alpine` → `alpine:3.22`; слои `go.mod go.sum` → `go mod download` → `COPY . .`;
   `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"`; пользователь uid 10001; `HEALTHCHECK` через busybox `wget`
   на `/healthz`. Образ 27 MB против 37 MB у примера из лекции.
3. Сборка проверена на linux/arm64 нативно и linux/amd64 эмуляцией (50 с).

## Отклонённые варианты
| Вариант | Почему нет |
|---|---|
| `golang:1.22-alpine`, как в лекции | `go.mod requires go >= 1.26.0 (running go 1.22.12; GOTOOLCHAIN=local)` |
| `go 1.22` + client_golang v1.22.0, minio-go v7.0.88, x/time v0.10.0 | собирается, но зависимости устарели |
| `GOTOOLCHAIN=auto` в образе 1.22 | скачивает toolchain при каждой сборке |
| `alpine:latest`, root | непиннутый тег и root |
| distroless | нет wget/sh, HEALTHCHECK только флагом бинарника |

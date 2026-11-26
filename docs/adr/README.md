# Архитектурные решения (ADR)

Статус всех: принято 2026-11-26.

| ADR | Решение |
|---|---|
| [ADR-001](ADR-001-go-version.md) | go 1.26.0 и свежие зависимости, `golang:1.26-alpine` → `alpine:3.22`, non-root, HEALTHCHECK wget |
| [ADR-002](ADR-002-minio-from-source.md) | MinIO собирается из исходников `go install …@RELEASE.2025-10-15T17-29-55Z`; запасной вариант SeaweedFS 4.55 |
| [ADR-003](ADR-003-rate-limiter.md) | лимитер 1000/с, burst 5000, только на изменяющие методы |
| [ADR-004](ADR-004-wrk-in-docker.md) | wrk контейнером в сетевом пространстве `app`, перед тестом 10 пользователей |
| [ADR-005](ADR-005-metrics.md) | свой Registry, метки по шаблону маршрута, обёртка вокруг роутера, бакеты 25 мкс…2.5 с |

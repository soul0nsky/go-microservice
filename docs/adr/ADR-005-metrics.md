# ADR-005 — Метрики Prometheus и порядок обёрток

Статус: принято (2026-11-26).

## Решение
1. Свой `prometheus.NewRegistry()` на экземпляр сервера (+ Go и process collectors), `/metrics` через `promhttp.HandlerFor`.
2. Метрики: `http_requests_total{method,route,code}` (RPS — `rate()`), `http_request_duration_seconds{method,route}`
   histogram с бакетами 25, 50, 100, 250, 500 мкс, 1, 2.5, 5, 10, 25, 50, 100, 250, 500 мс, 1, 2.5 с;
   `http_requests_in_flight`, `http_rate_limited_total`, `worker_events_total{worker,result}`,
   `worker_queue_length{worker}`, `s3_operations_total{op,result}`. Ошибки — `code=~"4..|5.."`.
3. Цепочка: `recover → metrics → limiter(writes) → router`. Шаблон маршрута — `router.Match` во внешней обёртке;
   404 → `route="unmatched"`, 405 → `route="method_not_allowed"`. `router.Use` не используется: через него 404/405
   проходят мимо middleware.
4. Prometheus в compose (пиннутый тег, scrape 1 с). Запросы: `sum(rate(http_requests_total[15s]))` и
   `histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket[15s])))`.
5. `/metrics` мерит время обработчика (p99 ≈ 40 мкс), wrk — сквозное время с очередью соединений (мс).

## Отклонённые варианты
| Вариант | Почему нет |
|---|---|
| `init(){MustRegister}` в глобальный реестр | паника при повторной регистрации в тестах |
| метка `r.URL.Path` | 100 id → 100 серий |
| `DefBuckets` | 99.9 % в первом бакете 5 мс — p99 бессмыслен |
| Grafana | вне объёма задания |

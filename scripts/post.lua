-- POST /api/users со статичным телом: нагрузка на запись и на журнал операций в S3
-- (сравнить AUDIT_MODE=object и batch). В двух прогонах задания не используется.
wrk.method = "POST"
wrk.body   = '{"name":"bench","email":"bench@example.com"}'
wrk.headers["Content-Type"] = "application/json"

-- POST /api/users со статичным телом. Показывает лимитер на запись, это не бенчмарк.
wrk.method = "POST"
wrk.body   = '{"name":"bench","email":"bench@example.com"}'
wrk.headers["Content-Type"] = "application/json"

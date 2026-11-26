-- POST /api/users with a static body. Shows the write limiter, not a benchmark.
wrk.method = "POST"
wrk.body   = '{"name":"bench","email":"bench@example.com"}'
wrk.headers["Content-Type"] = "application/json"

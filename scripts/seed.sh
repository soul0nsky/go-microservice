#!/bin/sh
# Tops the in-memory store up to SEED_N users (default 10) via the public API.
# More users make GET /api/users slower, so the script refuses to go above N.
set -eu
BASE="${BASE_URL:-http://localhost:8080}"
N="${SEED_N:-10}"
count() { curl -fsS "$BASE/api/users" | grep -o '"id":' | wc -l | tr -d ' '; }
have=$(count)
if [ "$have" -gt "$N" ]; then
  echo "store has $have users (> $N); reset it: docker compose restart app" >&2
  exit 1
fi
i=$have
while [ "$i" -lt "$N" ]; do
  i=$((i + 1))
  curl -fsS -o /dev/null -X POST -H 'Content-Type: application/json' \
    -d "{\"name\":\"Seed User $i\",\"email\":\"seed$i@example.com\"}" "$BASE/api/users"
done
echo "users: $(count)"

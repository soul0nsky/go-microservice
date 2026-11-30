#!/usr/bin/env bash
# Проверки API пользователей: `smoke.sh crud` или `smoke.sh negative`.
# Код выхода 0, если каждый статус совпал с ожидаемым, иначе 1.
set -euo pipefail

BASE_URL=${BASE_URL:-http://localhost:8080}
MODE=${1:-crud}

tmp=$(mktemp)
hdr=$(mktemp)
big=$(mktemp)
trap 'rm -f "$tmp" "$hdr" "$big"' EXIT

fail=0
code=""

# call METHOD PATH EXPECTED_STATUS NOTE [BODY] [CONTENT_TYPE]
# Печатает одну строку и кладёт статус ответа в $code.
call() {
  local method=$1 path=$2 want=$3 note=$4 body=${5-} ctype=${6-application/json}
  local args=(-s -o "$tmp" -D "$hdr" -w '%{http_code}' -X "$method")
  if [ -n "$body" ]; then
    args+=(-H "Content-Type: $ctype" --data-binary "$body")
  fi
  code=$(curl "${args[@]}" "$BASE_URL$path")
  report "$method" "$path" "$want" "$note"
}

# callfile METHOD PATH EXPECTED_STATUS NOTE FILE: тело читается из файла.
callfile() {
  local method=$1 path=$2 want=$3 note=$4 file=$5
  code=$(curl -s -o "$tmp" -D "$hdr" -w '%{http_code}' -X "$method" \
    -H 'Content-Type: application/json' --data-binary "@$file" "$BASE_URL$path")
  report "$method" "$path" "$want" "$note"
}

report() {
  local method=$1 path=$2 want=$3 note=$4 detail
  detail=$(grep -o '"code":"[a-z_]*"' "$tmp" | head -n1 | cut -d'"' -f4 || true)
  if [ -z "$detail" ]; then
    detail=$(head -c 100 "$tmp" | tr -d '\r\n')
  fi
  if [ "$code" = 201 ]; then
    detail="Location: $(grep -i '^location:' "$hdr" | cut -d' ' -f2 | tr -d '\r') $detail"
  fi
  printf '%-6s %-18s %-22s -> %s %s\n' "$method" "$path" "$note" "$code" "$detail"
  if [ "$code" != "$want" ]; then
    echo "MISMATCH: expected $want, got $code"
    fail=1
  fi
}

crud() {
  call POST /api/users 201 "create" '{"name":"Иван Петров","email":"ivan@example.com"}'
  local id
  id=$(grep -o '"id":[0-9]*' "$tmp" | head -n1 | cut -d: -f2)
  call GET /api/users 200 "list"
  call PUT "/api/users/$id" 200 "replace" '{"name":"Иван Петров","email":"ivan.petrov@example.com"}'
  call GET "/api/users/$id" 200 "read one"
  call DELETE "/api/users/$id" 204 "delete"
  call GET "/api/users/$id" 404 "read deleted"
}

negative() {
  call POST /api/users 400 "broken json" '{"name":'
  call POST /api/users 400 "empty body"
  call POST /api/users 400 "unknown field" '{"name":"Bob","email":"bob@example.com","age":3}'
  call POST /api/users 400 "bad email" '{"name":"Bob","email":"bob"}'
  call POST /api/users 400 "empty name" '{"name":"  ","email":"bob@example.com"}'
  call GET /api/users/abc 400 "id is not a number"
  call GET /api/users/0 400 "id is zero"
  call GET /api/users/999999 404 "no such user"
  call PATCH /api/users/1 405 "method not allowed"
  # Начало валидного JSON, чтобы сработал предел размера, а не декодер.
  printf '{"name":"' >"$big"
  head -c 1100000 /dev/zero | tr '\0' 'a' >>"$big"
  printf '","email":"a@b.io"}' >>"$big"
  callfile POST /api/users 413 "body 1.1 MiB" "$big"
  call PUT /api/users/1 400 "id differs from path" '{"id":2,"name":"Bob","email":"bob@example.com"}'
}

case "$MODE" in
  crud) crud ;;
  negative) negative ;;
  *) echo "usage: $0 crud|negative" >&2; exit 2 ;;
esac
exit "$fail"

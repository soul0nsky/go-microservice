# ADR-004 — Нагрузочный тест: wrk в Docker

Статус: принято (2026-11-26).

## Решение
1. wrk — сервис `wrk` в docker-compose под профилем `load`, образ `deploy/wrk/Dockerfile` (alpine:3.22 + wrk 4.2.0),
   `network_mode: "service:app"`. Команда:
   `docker compose run --rm wrk wrk -t12 -c500 -d60s http://localhost:8080/api/users` — `localhost` здесь — сетевое
   пространство контейнера `app`.
2. Перед прогоном — 10 пользователей (`scripts/seed.sh`).
3. Почему не с хоста: прокси опубликованного порта Docker Desktop даёт 40.8k req/s и 12.04 мс; изнутри сети сервиса —
   около 300k req/s и 3.1–3.2 мс.
4. «0 ошибок» = в выводе нет строк `Socket errors` и `Non-2xx or 3xx responses` (wrk печатает их только при ненулевых).
5. Ложные `Socket errors: timeout N` в части прогонов: часы VM Docker Desktop шагают назад на 170–450 мкс раз в ~30 с,
   wrk меряет время через gettimeofday. Сервис при этом отвечает за десятки миллисекунд максимум.
6. avg у wrk 4.2.0 включает поправку coordinated omission, поэтому он больше 500/RPS.

## Отклонённые варианты
| Вариант | Почему нет |
|---|---|
| wrk с хоста | 12–17 мс |
| контейнер в сети compose (`http://app:8080`) | те же цифры, но URL отличается от команды задания |
| пропатченный wrk | не тот wrk, что в задании |

# go-microservice

REST-сервис пользователей на Go. Что внутри:

- CRUD на `/api/users` с проверкой входных данных (имя, email);
- фоновые горутины: аудит изменений, уведомления, журнал ошибок;
- ограничитель частоты запросов на запись (1000 запросов/с, burst 5000);
- метрики Prometheus: число запросов, время ответа, ошибки;
- интеграция с S3 (MinIO): аудит пишется в бакет, список пользователей можно выгрузить туда же;
- запуск одной командой через Docker Compose, нагрузочный тест wrk в контейнере.

Учебная работа: НИЯУ МИФИ, дисциплина «Высоконагруженные системы», домашнее задание №2 «Разработка и интеграция
микросервиса на Go».

## 1. Что нужно

- Docker с Compose v2 (Docker Desktop на macOS и Windows, Docker Engine на Linux). Проверка: `docker compose version`.
- Свободные порты 8080, 9000, 9001 и 9090.
- Интернет при первом запуске: образы скачиваются из Docker Hub, а MinIO собирается из исходников через proxy.golang.org.
  Официальный образ сервера MinIO на ноябрь 2026 года в Docker Hub не публикуется, поэтому сборка своя
  (`deploy/minio/Dockerfile`, решение описано в `docs/adr/ADR-002`).
- Для запуска тестов: Go 1.26 или новее. Для работы самого сервиса Go не нужен.

Проверено на linux/arm64 (Apple M4 Pro, Docker Desktop) и linux/amd64.

## 2. Запуск

```bash
git clone https://github.com/soul0nsky/go-microservice.git
cd go-microservice
docker compose up -d --build --wait
docker compose ps
```

Первый запуск занимает 1–2 минуты: собираются образы сервиса и MinIO. Флаг `--wait` возвращает управление, когда все
сервисы прошли проверку здоровья. В выводе `docker compose ps` у `app`, `minio` и `prometheus` в колонке STATUS должно
быть `(healthy)`.

Файл `.env` не нужен: у всех настроек есть значения по умолчанию (раздел 7).

| Сервис | Адрес | Что это |
|---|---|---|
| app | http://localhost:8080 | API сервиса, `/healthz`, `/readyz`, `/metrics` |
| minio | http://localhost:9001 | веб-консоль MinIO, логин `minioadmin`, пароль `minioadmin` (учебные) |
| minio | localhost:9000 | S3 API, к нему обращается сервис |
| prometheus | http://localhost:9090 | интерфейс Prometheus, опрашивает `app:8080/metrics` раз в секунду |

Проверка, что сервис жив:

```bash
curl -s localhost:8080/healthz
curl -s localhost:8080/readyz
```

Ответы: `{"status":"ok"}` и `{"status":"ready","s3":"ok"}`. Поле `s3` выставляется один раз при старте, когда сервис
создал или нашёл бакет. Если MinIO упадёт позже, `/readyz` этого не покажет, а выгрузка ответит 503.

## 3. Работа с API

| Метод | Путь | Успех | Ошибки |
|---|---|---|---|
| GET | `/api/users` | 200, JSON-массив | |
| POST | `/api/users` | 201, заголовок `Location`, созданный пользователь | 400, 413, 429 |
| GET | `/api/users/{id}` | 200 | 400, 404 |
| PUT | `/api/users/{id}` | 200 | 400, 404, 413, 429 |
| DELETE | `/api/users/{id}` | 204 | 400, 404, 429 |
| POST | `/api/users/export` | 201, `{"bucket":…,"key":…,"count":…}` | 429, 503 если S3 недоступен |

Тело POST и PUT: `{"name":"…","email":"…"}`. Имя от 1 до 100 символов, email проверяется как адрес без лишних пробелов и
отображаемого имени. id назначает сервер, нумерация с 1. Данные хранятся в памяти и пропадают при перезапуске `app`.

Пример полного цикла:

```bash
curl -s -X POST -H 'Content-Type: application/json' \
  -d '{"name":"Ivan Petrov","email":"ivan@example.com"}' localhost:8080/api/users
curl -s localhost:8080/api/users
curl -s localhost:8080/api/users/1
curl -s -X PUT -H 'Content-Type: application/json' \
  -d '{"name":"Ivan P.","email":"ivan@example.com"}' localhost:8080/api/users/1
curl -s -i -X DELETE localhost:8080/api/users/1
```

Все ошибки приходят в одном формате:

```json
{"error":{"code":"validation_failed","message":"email: invalid address","request_id":"…"}}
```

| Код ответа | `code` | Когда |
|---|---|---|
| 400 | `invalid_json` | битый JSON, пустое тело, неизвестное поле |
| 400 | `validation_failed` | неверное имя или email |
| 400 | `invalid_id` | id в пути не число или 0 |
| 400 | `id_mismatch` | в теле PUT указан id, не совпадающий с путём |
| 404 | `not_found` | нет такого пользователя или пути |
| 405 | `method_not_allowed` | метод не поддерживается, разрешённые в заголовке `Allow` |
| 413 | `body_too_large` | тело больше 1 МиБ |
| 429 | `rate_limited` | превышен лимит запросов на запись |
| 503 | `storage_unavailable` | S3 недоступен при выгрузке |
| 500 | `internal` | паника в обработчике, перехвачена |

Готовые проверки всех случаев:

```bash
bash scripts/smoke.sh crud
bash scripts/smoke.sh negative
```

Каждая печатает по строке на запрос (метод, путь, ожидаемый и полученный код) и завершается с кодом 0, если всё совпало.

## 4. Фоновые задачи и журнал

Обработчик не ждёт фоновых задач: событие кладётся в буферизованный канал, дальше его забирает один из трёх воркеров.

| Воркер | Какие события | Что делает |
|---|---|---|
| аудит | создание, изменение, удаление, выгрузка | пишет строку в журнал и копит пачку для MinIO |
| уведомления | создание и удаление | пишет в журнал `notification sent` с email |
| ошибки | ответы 400 и 413, паники, сбои S3 (404, 405 и 429 событий не создают) | пишет в журнал `error event` |

Журнал сервиса (JSON, по строке на событие):

```bash
docker compose logs --no-log-prefix app | grep -E '"msg":"(audit|notification sent|error event)"'
```

При остановке (`docker compose stop` или `down`) сервис перестаёт принимать запросы, дочитывает очереди и записывает
последнюю пачку аудита. На это отведено `SHUTDOWN_TIMEOUT` (10 с), Docker ждёт 15 с.

## 5. Интеграция с MinIO (S3)

Сервис использует бакет `users-audit`, при старте создаёт его, если бакета нет. Что туда попадает:

- аудит: пачки по 100 событий или раз в 5 с, формат JSONL, путь `audit/ГГГГ/ММ/ДД/ччммсс-<номер>.jsonl`;
- выгрузка: по запросу `POST /api/users/export` снимок всех пользователей в `exports/users-<время>-<4 hex>.json`.

```bash
curl -s -X POST localhost:8080/api/users/export
```

Ответ: `{"bucket":"users-audit","key":"exports/users-….json","count":N}`. Посмотреть объекты можно в консоли
http://localhost:9001 (Object Browser, бакет `users-audit`) или из контейнера:

```bash
docker compose exec minio find /data/users-audit/exports -name xl.meta
docker compose exec minio find /data/users-audit/audit -name xl.meta | wc -l
```

MinIO хранит каждый объект как папку с файлом `xl.meta`, поэтому ищется именно он. Данные лежат в томе `minio-data` и
переживают `docker compose down`.

Если MinIO недоступен, CRUD продолжает работать, выгрузка отвечает 503, запись пачки аудита делается до 3 попыток.
Когда MinIO вернётся, выгрузка снова отвечает 201. Если MinIO не было уже при старте сервиса, сервис ждёт бакет в фоне
и создаёт его, как только хранилище поднимется.

## 6. Метрики и Prometheus

```bash
curl -s localhost:8080/metrics | grep -E '^http_(requests_total|rate_limited_total|requests_in_flight)'
```

Полный вывод `/metrics` длинный: у гистограммы 17 строк бакетов на каждый маршрут и метод.

| Метрика | Что считает |
|---|---|
| `http_requests_total{method,route,code}` | запросы по методу, шаблону маршрута и коду ответа |
| `http_request_duration_seconds{method,route}` | гистограмма времени обработки (бакеты от 25 мкс до 2.5 с) |
| `http_requests_in_flight` | запросы в обработке прямо сейчас |
| `http_rate_limited_total` | ответы 429 от лимитера |
| `worker_events_total{worker,result}` | события воркеров |
| `worker_queue_length{worker}` | длина очередей воркеров |
| `s3_operations_total{op,result}` | операции с S3 |

В Prometheus (http://localhost:9090, вкладка Query, кнопка Add query для каждого запроса, затем Execute и вкладка
Graph):

```text
sum(rate(http_requests_total{route="/api/users",method="GET"}[15s]))
histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket{route="/api/users",method="GET"}[15s])))
sum by (code) (rate(http_requests_total{code=~"4..|5.."}[15s]))
```

Первый запрос показывает число запросов в секунду, второй 99-й процентиль времени обработчика, третий ошибки по кодам.

## 7. Настройки

Чтобы изменить настройку, скопируйте `.env.example` в `.env`, поправьте значение и перезапустите:
`docker compose up -d --wait`.

| Переменная | По умолчанию | Что задаёт |
|---|---|---|
| `HTTP_ADDR` | `:8080` | адрес сервиса внутри контейнера |
| `RATE_LIMIT_RPS` | `1000` | лимит запросов на запись в секунду |
| `RATE_LIMIT_BURST` | `5000` | запас на всплеск |
| `S3_ENDPOINT` | `minio:9000` | адрес S3 |
| `S3_BUCKET` | `users-audit` | бакет |
| `S3_USE_SSL` | `false` | HTTPS к S3 |
| `MINIO_ROOT_USER` / `MINIO_ROOT_PASSWORD` | `minioadmin` / `minioadmin` | логин MinIO, они же ключи S3 для сервиса |
| `AUDIT_BATCH_SIZE` | `100` | событий в одной пачке аудита |
| `AUDIT_FLUSH_INTERVAL` | `5s` | как часто сбрасывать неполную пачку |
| `LOG_LEVEL` | `info` | уровень журнала |
| `SHUTDOWN_TIMEOUT` | `10s` | время на корректную остановку |

Неверное значение (например, `RATE_LIMIT_RPS=abc`) останавливает сервис при старте с сообщением, какая переменная
неверна.

## 8. Нагрузочный тест

```bash
scripts/seed.sh
docker compose run --rm wrk wrk -t12 -c500 -d60s http://localhost:8080/api/users
```

`scripts/seed.sh` доводит число пользователей до 10: `GET /api/users` отдаёт весь список, и от его размера зависит
задержка. Если пользователей уже больше 10, скрипт попросит сбросить хранилище командой `docker compose restart app`.

Контейнер `wrk` при первом запуске собирается сам. Он работает в сетевом пространстве контейнера `app`, поэтому
`localhost:8080` здесь и есть сервис в Docker. С хоста macOS узким местом становится проброс портов Docker Desktop
(около 40 тыс. запросов/с и 12 мс), изнутри сети сервиса получается около 300 тыс. запросов/с и 3.1–3.2 мс средней
задержки (Apple M4 Pro, Docker Desktop, 12 CPU). Если в выводе нет строк `Socket errors` и `Non-2xx`, ошибок не было.

Проверка лимитера отдельным коротким прогоном (лимит действует только на POST, PUT и DELETE, обоснование в
`docs/adr/ADR-003`):

```bash
docker compose run --rm wrk wrk -t2 -c10 -d15s -s /scripts/post.lua http://localhost:8080/api/users
curl -s localhost:8080/metrics | grep -E '^http_rate_limited_total|code="(201|429)",method="POST"'
```

Ожидается около 20 тыс. ответов 201 (5000 сразу и по 1000 в секунду) и остальные 429. После этого прогона в хранилище
20 тыс. пользователей: перед следующим тестом GET выполните `docker compose restart app`.

## 9. Тесты

```bash
go vet ./...
go test -race -count=1 ./...
```

Нужен Go 1.26+. Тесты не требуют Docker: S3 в них подменён. Тест с настоящим MinIO запускается, только если заданы
`S3_TEST_ENDPOINT`, `S3_TEST_ACCESS_KEY` и `S3_TEST_SECRET_KEY`, иначе пропускается.

## 10. Остановка

```bash
docker compose down
```

Стек остановится, данные MinIO останутся в томе. Чтобы удалить и их: `docker compose down -v`.

## 11. Если что-то не так

| Симптом | Что сделать |
|---|---|
| `port is already allocated` | порт занят другой программой: освободить 8080, 9000, 9001 или 9090 |
| сборка MinIO падает на загрузке модулей | нет доступа к proxy.golang.org; запасной вариант ниже |
| `seed.sh` пишет `store has N users (> 10)` | `docker compose restart app` |
| выгрузка отвечает 503 | `docker compose ps`: MinIO должен быть `healthy`; журнал `docker compose logs app \| grep s3` |

Запасной вариант S3: если MinIO не собирается, сервис `minio` в `docker-compose.yml` можно заменить на
`chrislusf/seaweedfs:4.55` (`weed mini -dir=/data`, S3 на порту 8333, ключи в `AWS_ACCESS_KEY_ID` /
`AWS_SECRET_ACCESS_KEY`) и задать `S3_ENDPOINT=s3:8333`. Код сервиса при этом не меняется.

## 12. Структура проекта

```text
main.go            сборка зависимостей, запуск и корректная остановка
handlers/          роутер, CRUD пользователей, выгрузка
services/          хранилище, воркеры событий, интеграция с S3
metrics/           реестр Prometheus и middleware
models/            модель User и проверка входных данных
utils/             конфигурация, логгер, лимитер, recover, формат ошибок
deploy/            Dockerfile для MinIO и wrk, конфигурация Prometheus
scripts/           smoke-проверки, наполнение, нагрузка POST, сборка архива
docs/adr/          архитектурные решения
```

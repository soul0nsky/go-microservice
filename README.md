# go-microservice

REST-сервис пользователей на Go. Что внутри:

- CRUD на `/api/users` с проверкой входных данных (имя, email);
- фоновые горутины: аудит изменений, уведомления, журнал ошибок;
- ограничитель частоты запросов к API: `RATE_LIMIT` запросов/с (по умолчанию 1000), `RATE_BURST` 100;
- метрики Prometheus: число запросов, время ответа, ошибки; у `http_requests_total` метки `method`, `endpoint`, `status`;
- интеграция с S3 (MinIO): журнал операций, на каждый POST, PUT и DELETE горутина пишет JSON-объект в бакет;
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
создал или нашёл бакет. Если MinIO упадёт позже, `/readyz` этого не покажет, а в журнале появятся `audit object lost`.

## 3. Работа с API

| Метод | Путь | Успех | Ошибки |
|---|---|---|---|
| GET | `/api/users` | 200, JSON-массив | 429 |
| POST | `/api/users` | 201, заголовок `Location`, созданный пользователь | 400, 413, 429 |
| GET | `/api/users/{id}` | 200 | 400, 404, 429 |
| PUT | `/api/users/{id}` | 200 | 400, 404, 413, 429 |
| DELETE | `/api/users/{id}` | 204 | 400, 404, 429 |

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
| 429 | `rate_limited` | превышен лимит запросов, заголовок `Retry-After: 1` |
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
| аудит | создание, изменение, удаление | пишет строку в журнал и JSON-объект в MinIO (раздел 5) |
| уведомления | создание и удаление | пишет в журнал `notification sent` с email |
| ошибки | ответы 400 и 413, паники, сбои S3 (404, 405 и 429 событий не создают) | пишет в журнал `error event` |

Журнал сервиса (JSON, по строке на событие):

```bash
docker compose logs --no-log-prefix app | grep -E '"msg":"(audit|audit object stored|notification sent|error event)"'
```

При остановке (`docker compose stop` или `down`) сервис перестаёт принимать запросы, дочитывает очереди и записывает
оставшиеся объекты аудита. На это отведено `SHUTDOWN_TIMEOUT` (10 с), Docker ждёт 15 с.

## 5. Интеграция с MinIO (S3)

Сценарий — журнал операций. Пользователи в S3 не хранятся, они живут в памяти сервиса. В бакет `users-audit` (сервис
создаёт его при старте) попадает запись о каждой операции POST, PUT и DELETE:

1. Обработчик выполняет операцию, кладёт событие в буферизованный канал и сразу отвечает клиенту, S3 он не ждёт.
2. Горутина аудита забирает событие и пишет его отдельным JSON-объектом через `minio-go` (`PutObject`).
3. При сбое делается до 3 попыток (2 повтора с паузой 250 и 500 мс), всё в пределах 10 с; ключ остаётся тем же,
   дубликатов нет.

Ключ объекта: `audit/ГГГГ/ММ/ДД/ччммсс.микросекунды-<операция>-<id>-<номер>.json`, например
`audit/2026/12/03/153012.123456-create-1-1.json`. Тело — одно событие:

```json
{"kind":"user","action":"CREATE","user_id":1,"request_id":"…","at":"2026-12-03T15:30:12.123456Z"}
```

Email и имя пользователя в объект не попадают: журнал ссылается на пользователя только по `id`.

Посмотреть объекты: консоль http://localhost:9001 (Object Browser, бакет `users-audit`) или из контейнера:

```bash
docker compose exec minio find /data/users-audit/audit -name xl.meta
docker compose exec minio sh -c 'cat /data/users-audit/audit/*/*/*/*.json/xl.meta' | LC_ALL=C strings | grep -o '{"kind"[^}]*}'
```

MinIO хранит каждый объект как папку с файлом `xl.meta`, поэтому ищется именно он. Данные лежат в томе `minio-data` и
переживают `docker compose down`.

**Режим пачек** под высокую нагрузку на запись: `AUDIT_MODE=batch`. Горутина копит до `AUDIT_BATCH_SIZE` событий (100)
или `AUDIT_FLUSH_INTERVAL` (5 с) и пишет их одним объектом JSONL `audit/ГГГГ/ММ/ДД/ччммсс-batch-<номер>.jsonl`, по
строке на событие: один запрос в S3 на 100 операций вместо 100 запросов. По умолчанию режим `object`.

Если MinIO недоступен, CRUD продолжает работать: событие после 3 попыток пишется в журнал как `audit object lost` и
учитывается в `s3_operations_total{op="put_audit",result="error"}`. Если MinIO не было уже при старте, сервис ждёт бакет
в фоне и создаёт его, как только хранилище поднимется.

## 6. Метрики и Prometheus

```bash
curl -s localhost:8080/metrics | grep -E '^http_(requests_total|rate_limited_total|requests_in_flight)'
```

Полный вывод `/metrics` длинный: у гистограммы 17 строк бакетов на каждый маршрут и метод.

| Метрика | Что считает |
|---|---|
| `http_requests_total{method,endpoint,status}` | запросы по методу, шаблону маршрута и коду ответа |
| `http_request_duration_seconds{method,endpoint}` | гистограмма времени обработки (бакеты от 25 мкс до 2.5 с) |
| `http_requests_in_flight` | запросы в обработке прямо сейчас |
| `http_rate_limited_total` | ответы 429 от лимитера |
| `worker_events_total{worker,result}` | события воркеров |
| `worker_queue_length{worker}` | длина очередей воркеров |
| `s3_operations_total{op,result}` | операции с S3 |

В Prometheus (http://localhost:9090, вкладка Query, кнопка Add query для каждого запроса, затем Execute и вкладка
Graph):

```text
sum(rate(http_requests_total{endpoint="/api/users",method="GET"}[15s]))
histogram_quantile(0.99, sum by (le) (rate(http_request_duration_seconds_bucket{endpoint="/api/users",method="GET"}[15s])))
sum by (status) (rate(http_requests_total{status=~"4..|5.."}[15s]))
```

Первый запрос показывает число запросов в секунду, второй 99-й процентиль времени обработчика, третий ошибки по кодам.
Паника в обработчике тоже видна: `Recover` превращает её в 500, а метрики стоят снаружи него.

`worker_events_total{worker="audit",result="ok"}` значит, что событие обработано без паники. Неудачная запись в S3
видна отдельно: `s3_operations_total{op="put_audit",result="error"}` и строка `audit object lost` в журнале.

## 7. Настройки

Чтобы изменить настройку, скопируйте `.env.example` в `.env`, поправьте значение и перезапустите:
`docker compose up -d --wait`. Для одной сессии терминала хватит `export RATE_LIMIT=1000000` перед командами `docker compose`.

| Переменная | По умолчанию | Что задаёт |
|---|---|---|
| `HTTP_ADDR` | `:8080` | адрес сервиса внутри контейнера |
| `RATE_LIMIT` | `1000` | лимит запросов к API в секунду (GET тоже) |
| `RATE_BURST` | `100` | запас на всплеск |
| `S3_ENDPOINT` | `minio:9000` | адрес S3 |
| `S3_BUCKET` | `users-audit` | бакет |
| `S3_USE_SSL` | `false` | HTTPS к S3 |
| `MINIO_ROOT_USER` / `MINIO_ROOT_PASSWORD` | `minioadmin` / `minioadmin` | логин MinIO, они же ключи S3 для сервиса |
| `AUDIT_MODE` | `object` | `object` — JSON-объект на операцию, `batch` — пачки JSONL |
| `AUDIT_BATCH_SIZE` | `100` | событий в одной пачке (только `batch`) |
| `AUDIT_FLUSH_INTERVAL` | `5s` | как часто сбрасывать неполную пачку (только `batch`) |
| `LOG_LEVEL` | `info` | уровень журнала |
| `SHUTDOWN_TIMEOUT` | `10s` | время на корректную остановку |

Неверное значение (например, `RATE_LIMIT=abc`) останавливает сервис при старте с сообщением, какая переменная
неверна.

## 8. Нагрузочный тест

Два прогона, burst в обоих 100. Контейнер `wrk` при первом запуске собирается сам. Он работает в сетевом пространстве
контейнера `app`, поэтому `localhost:8080` здесь и есть сервис в Docker. С хоста macOS узким местом стал бы проброс
портов Docker Desktop, а не сервис.

**Прогон 1, производительность.** Лимит фактически снят, проверяется скорость сервиса:

```bash
export RATE_LIMIT=1000000
docker compose up -d --wait app
scripts/seed.sh
docker compose run --rm --no-deps wrk wrk -t2 -c20 -d30s http://localhost:8080/api/users
```

Нужно: `Requests/sec` больше 1000, `Latency Avg` меньше 10 мс, в выводе нет строк `Socket errors` и `Non-2xx`.
`scripts/seed.sh` доводит число пользователей до 10: `GET /api/users` отдаёт весь список, и от его размера зависит
задержка. `up -d` с новым `RATE_LIMIT` пересоздаёт контейнер `app`, хранилище в памяти при этом пустое.

Какой лимит стоит у запущенного сервиса, видно по строке конфигурации в его журнале (ключи S3 туда не пишутся):

```bash
docker compose logs --no-log-prefix app | grep -o '"rate_limit":[0-9]*,"rate_burst":[0-9]*' | tail -1
```

Вместо `export` можно поменять значение прямо в `docker-compose.yml`: `RATE_LIMIT: 1000000` (для прогона 2 —
`RATE_LIMIT: 1000`) и выполнить `docker compose up -d --wait app`.

`export`, а не `RATE_LIMIT=… docker compose up`: каждая команда `docker compose` заново читает переменные, и без
`export` следующая команда вернула бы `app` к лимиту по умолчанию. `--no-deps` у wrk — вторая страховка: `run` не
трогает `app` и бьёт ровно в тот контейнер, который уже запущен.

**Прогон 2, лимитер.** Лимит 1000 запросов/с:

```bash
export RATE_LIMIT=1000
docker compose up -d --wait app
scripts/seed.sh
docker compose run --rm --no-deps wrk wrk -t2 -c20 -d10s http://localhost:8080/api/users
curl -s localhost:8080/metrics | grep -E '^http_requests_total\{.*status="429"|^http_rate_limited_total'
```

Нужно: в выводе wrk строка `Non-2xx or 3xx responses`, в `/metrics` строка
`http_requests_total{endpoint="/api/users",method="GET",status="429"} N`. За 10 с проходит около 10 100 запросов
(100 сразу и по 1000 в секунду), остальные получают 429. Лимитер не ждёт токен, а сразу отвечает 429, поэтому задержка
принятых запросов не растёт. Почему лимит действует и на GET — `docs/adr/ADR-003`.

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
| в журнале `audit object lost` | `docker compose ps`: MinIO должен быть `healthy`; журнал `docker compose logs app \| grep s3` |

Запасной вариант S3: если MinIO не собирается, сервис `minio` в `docker-compose.yml` можно заменить на
`chrislusf/seaweedfs:4.55` (`weed mini -dir=/data`, S3 на порту 8333, ключи в `AWS_ACCESS_KEY_ID` /
`AWS_SECRET_ACCESS_KEY`) и задать `S3_ENDPOINT=s3:8333`. Код сервиса при этом не меняется.

## 12. Структура проекта

```text
main.go            сборка зависимостей, запуск и корректная остановка
handlers/          роутер, CRUD пользователей
services/          хранилище, воркеры событий, журнал операций в S3
metrics/           реестр Prometheus и middleware
models/            модель User и проверка входных данных
utils/             конфигурация, логгер, лимитер, recover, формат ошибок
deploy/            Dockerfile для MinIO и wrk, конфигурация Prometheus
scripts/           smoke-проверки, наполнение, сборка архива
docs/adr/          архитектурные решения
```

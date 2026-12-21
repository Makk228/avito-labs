# TripGo — лабораторная работа 3

Сервис создания и завершения поездок, записи координат и получения маршрута.
Выполнена обязательная часть ЛР3: транзакционное сохранение координат, SQL-выборка
устаревших поездок с индексом, сканер, ограниченная FIFO-очередь, worker pool,
HTTP-гейтвей Push Service и телеметрия. Задания со звёздочкой не добавлены:
выборка идёт без LIMIT, очередь — буферизованный канал.

## Запуск

Нужны Go 1.26+, make, Docker, golangci-lint v2.15.0 и
[tripgoctl](https://github.com/course-go-autumn-2026/course-infra).
Для race detector необходим C-компилятор; на Windows проверки можно выполнить
в Linux/WSL или Go-контейнере с доступом к Docker.

```sh
tripgoctl cluster start
tripgoctl environment start
tripgoctl connect
make migrate
make run
```

В корне находится environment.toml именно ЛР3:
PostgreSQL, observability и Push Service. Адреса БД, OTLP и PUSH_HTTP_URL берутся
из .env, созданного tripgoctl. Makefile загружает .env.example, затем .env.
Локальные env, инструменты, кеши и сборки в git не входят.

```sh
make generate
make fmt
make lint
make test TEST_COUNT=2
make test-integration
```

Тесты выполняются с -race. Интеграционные тесты используют настоящий PostgreSQL
через testcontainers; каждому тесту выделяется отдельная схема с собственными
миграциями. TEST_DATABASE_URL позволяет использовать другую тестовую БД, где
разрешено создание схем. Общие таблицы сервиса тесты не очищают.
Goleak проверяет пакеты positions, keycleanup и container.

Для локальной альтернативы PostgreSQL и observability оставлены Compose-файлы
deploy/docker-compose.yaml и deploy/docker-compose.observability.yaml.
Push Service в этом варианте нужно запустить из официального окружения курса.
В Docker-целях loopback-адреса переводятся в host.docker.internal; для Compose
адрес пушей переопределяется COMPOSE_PUSH_HTTP_URL.

## Структура

```text
cmd/trip-service → container
                    ├─ http/position/{save,list} → usecase/position/{save,list} → domain
                    ├─ http/trip/{create,get,finish} → usecase/trip/{create,get,finish}
                    ├─ repository/{trip,position,idempotency} → PostgreSQL
                    ├─ worker/positions → gateway/push → Push Service
                    └─ infra/{postgres,telemetry,system}
```

Интерфейсы объявлены у потребителей в contract.go, моки генерируются рядом.
Зависимости передаются структурами Dependencies; логгер, часы и тикер также
передаются через интерфейсы. Слои проверяются depguard. В домене нет SQL,
HTTP и OpenTelemetry.

## Координаты и маршрут

```sh
curl -i -X POST "http://localhost:8080/api/v1/trips/$TRIP_ID/positions" \
  -H 'Content-Type: application/json' \
  -d '{"coordinates":{"latitude":59.935,"longitude":30.335},"recorded_at":"2026-11-20T12:00:00Z"}'

curl -i "http://localhost:8080/api/v1/trips/$TRIP_ID/positions"
```

POST возвращает 201 и сохранённую точку. Координаты проверяются по диапазону;
recorded_at обязателен, должен быть RFC 3339 и не может опережать часы сервиса
более чем на минуту. Пустое тело, null, пропущенные/неизвестные поля, лишний
JSON и превышение 64 KiB отклоняются. Ошибки: 400 invalid_request,
404 trip_not_found, 409 trip_completed; внутренние ошибки скрыты за 500.

Usecase получает поездку через SELECT FOR UPDATE, проверяет active, вставляет
точку и обновляет last_position_at в одной транзакции TxManager. Блокировка
сериализует сохранение с конкурентным завершением поездки. Watermark обновляется
выражением GREATEST(last_position_at, recorded_at) в SQL: запоздалая точка не
сдвигает время назад. Отмена задачи и tripgo.positions.saved происходят после
успешного commit; при откате не выполняются.

GET отдаёт все точки, включая маршрут завершённой поездки, в порядке
recorded_at, id по возрастанию. Пустой маршрут — positions: [], отсутствующая
поездка — 404. Обычный GET поездки теперь возвращает актуальный last_position_at.

Добавлены только миграции 00004 и 00005; прежние миграции сохранены.
Индекс по существующей таблице trips создаётся CONCURRENTLY отдельной
миграцией без транзакции. Проверены up → down → up.

## Опрос устаревших поездок

```text
time.Ticker → SQL-сканер → buffered channel → фиксированные воркеры → HTTP Push Service
                                ↑
                  сохранённая координата отменяет задачу
```

На каждом тике выполняется один запрос. Он выбирает active-поездки, для которых
COALESCE(last_position_at, started_at) старше текущего времени минус
POSITION_STALE_AFTER. Временное условие и сортировка выполняются в SQL.
Сначала идут самые давно молчащие поездки, при равенстве — по id.
Частичный индекс trips_active_last_position_idx использует то же выражение,
покрывает driver_id и содержит только active-поездки.

Сканер работает последовательно, обходы не накладываются. Offer использует
неблокирующий select: заполненная очередь даёт dropped и Warn. Такая поездка
остаётся устаревшей в БД и будет повторно рассмотрена на следующем тике.
Прогрева состояния после рестарта нет.

Канал имеет ёмкость POSITION_QUEUE_SIZE. Запускается ровно POSITION_WORKERS
долгоживущих воркеров; горутин на поездку или задачу нет. Mutex защищает
pending и число занятых воркеров. Pending удерживает задачу до завершения
обработки, поэтому следующий тик не ставит её повторно.

После commit координаты Cancel удаляет задачу из pending. Элемент физически
остаётся в FIFO до чтения: воркер распознаёт отмену и не вызывает Push Service.
Сравниваются указатели задач, поэтому старый отменённый элемент не удалит новую
задачу той же поездки. Уже начатый внешний запрос мог дойти до устройства —
отозвать отправленную команду нельзя.

Каждая попытка имеет PUSH_REQUEST_TIMEOUT. Отправляется один POST /api/v1/push:
kind=REQUEST_POSITION, recipient_id=driver_id, data.trip_id=id поездки.
Гейтвей использует собственные http.Client и Transport с таймаутами,
закрывает ответы, различает HTTPError со статусом и обёрнутую транспортную
ошибку. Ретраев, rate limiter и переходов по redirect нет.

Время последней отправки не хранится. Пауза повторного опроса — период тикера.
FIFO не обеспечивает общий приоритет между тиками. SQL без LIMIT временно
загружает всю выборку; постоянного кеша поездок нет. Это упрощения обязательной
части ТЗ, их ограничения сохранены явно.

## Конфигурация

Все переменные перечислены в .env.example. Env загружается caarlos0/env/v11,
правила заданы тегами validator/v10. Нулевые/отрицательные размеры и интервалы
отклоняются при старте. PUSH_HTTP_URL обязателен.

| Переменная | Значение примера / назначение |
|---|---|
| POSITION_CHECK_INTERVAL | 30s — период проверки и повторного пуша |
| POSITION_STALE_AFTER | 60s — допустимое отсутствие координат |
| POSITION_WORKERS | 4 — размер пула |
| POSITION_QUEUE_SIZE | 100 — ёмкость FIFO |
| PUSH_HTTP_URL | http://localhost:8090; в окружении курса — адрес из .env |
| PUSH_REQUEST_TIMEOUT | 1s — бюджет одной попытки |
| HTTP_ADDR | :8080 |
| HTTP_READ_TIMEOUT / HTTP_READ_HEADER_TIMEOUT | 5s / 2s |
| HTTP_WRITE_TIMEOUT / HTTP_IDLE_TIMEOUT | 10s / 60s |
| DATABASE_URL | PostgreSQL из .env |
| DATABASE_MAX_CONNS / DATABASE_MIN_CONNS | 10 / 2 |
| DATABASE_MAX_CONN_LIFETIME | 30m |
| DATABASE_CONNECT_TIMEOUT / DATABASE_QUERY_TIMEOUT | 5s / 3s |
| SHUTDOWN_TIMEOUT | 10s — общий бюджет остановки |
| LOG_LEVEL | info; также debug, warn, error |
| IDEMPOTENCY_KEY_TTL / IDEMPOTENCY_CLEANUP_INTERVAL | 24h / 1h; сохранены из ЛР1 |
| SERVICE_VERSION | local |
| OTEL_SERVICE_NAME / OTEL_RESOURCE_ATTRIBUTES | trip-service / атрибуты ресурса |
| OTEL_EXPORTER_OTLP_ENDPOINT | полный URL коллектора из .env |
| OTEL_EXPORTER_OTLP_PROTOCOL | http/protobuf либо grpc |
| OTEL_TRACES_SAMPLER | parentbased_always_on; поддерживаются стандартные samplers SDK |
| OTEL_TRACES_SAMPLER_ARG | доля 0..1 для traceidratio и parentbased_traceidratio |
| OTEL_EXPORTER_OTLP_TIMEOUT / OTEL_METRIC_EXPORT_INTERVAL | 1000 / 5000, миллисекунды |
| COMPOSE_OTLP_ENDPOINT / COMPOSE_PUSH_HTTP_URL | адреса соседей для Compose |
| TEST_DATABASE_URL | необязательная БД репозиторных тестов |

## Остановка

Порядок виден в Container.Run:

1. HTTP Shutdown прекращает приём и ждёт выполняющиеся запросы.
2. Отменяется контекст сканера; его текущий запрос БД прерывается, тикер
   останавливается и единственный producer закрывает канал.
3. Воркеры дорабатывают FIFO с независимым от сканера контекстом.
   Wait получает оставшийся общий SHUTDOWN_TIMEOUT. При исчерпании бюджета
   отменяется текущий I/O, воркеры выходят; приложение логирует ошибку.
4. Закрывается HTTP-клиент; телеметрия сбрасывается при ещё открытой БД,
   затем закрывается пул PostgreSQL.

Уже отменённые задачи не отправляются. Задачи, не успевшие доработать за
бюджет, восстанавливаются из устаревших строк БД после рестарта.

## Телеметрия и проверка

| Метрика | Тип / атрибуты |
|---|---|
| tripgo.positions.saved | counter |
| tripgo.stale_checks | counter, result=queued/duplicate/dropped |
| tripgo.position_requests.queue.size | gauge |
| tripgo.position_requests.workers.active | gauge |
| tripgo.position_requests | counter, result=success/error/cancelled |
| tripgo.position_requests.duration | histogram в секундах, result |

Спан positions.request — новый корень со span link к positions.scan.
Исходящий HTTP-вызов — отдельный client span с W3C traceparent. БД
инструментирована на уровне пула. Бизнес-код не обращается к глобальному SDK.

Тесты проверяют все обязательные сценарии ЛР3, конкурентную работу пула,
отмену и замену задачи, дедупликацию, переполнение, отсутствие наложения тиков,
доработку очереди, принудительную отмену I/O, span link, ошибки HTTP-гейтвея,
SQL-выборку, сортировку, монотонность watermark и реальные rollback.
Время подменяется, синхронизация — каналами и WaitGroup, без time.Sleep.
Моки проверяют входные значения; сценарии usecase задают setup и ожидаемый
результат, общий цикл не содержит ветвлений.

Материалы сдачи для ветки homework/03 и PR в main:

- [Описание PR и проверка 11 пунктов](artifacts/lab3/PR_DESCRIPTION.md).
- [EXPLAIN ANALYZE на 5000 поездках](artifacts/lab3/explain-analyze.txt).
- [Точный SQL из репозитория](artifacts/lab3/explain.sql).
- [Живые HTTP-проверки](artifacts/lab3/http-checks.json).
- Дашборд: deploy/observability/grafana/dashboards/lab3.json.

![Метрики пула под нагрузкой](artifacts/lab3/pool-load.jpg)

Предыдущие отчёты ЛР2 сохранены в artifacts/VERIFICATION.md и artifacts/RECHECK.md.

## Лабораторная 4: gRPC и Kafka

Ветка `homework/04` продолжает `homework/03`. HTTP и gRPC вызывают одинаковые usecase.
`make generate` генерирует HTTP-контракт, protobuf и моки. Для protobuf нужен `protoc`, Go-плагины закреплены в `go.mod`.

Запуск: `tripgoctl environment start`, `tripgoctl connect`, `make migrate`, `make run`.
`GRPC_ADDR` по умолчанию `:9091`. Включены health и reflection:

```sh
grpcurl -plaintext localhost:9091 list
grpcurl -plaintext -d '{"trip_id":"UUID"}' localhost:9091 tripgo.trip.v1.TripService/GetTrip
```

Методы: `CreateTrip`, `GetTrip`, `FinishTrip`, `AddPosition`, `ListPositions`.
Ошибка валидации → `InvalidArgument`, отсутствующая поездка → `NotFound`,
завершённая → `FailedPrecondition`, занятый водитель → `AlreadyExists`,
внутренняя ошибка → `Internal` без раскрытия подробностей.

При заполненном `PUSH_GRPC_ADDR` выбирается gRPC-гейтвей с переиспользуемым
соединением и `PUSH_REQUEST_TIMEOUT`. Иначе используется HTTP-гейтвей.

При заполненном `BROKER_BROKERS` (адреса через запятую) включается Kafka:

| Топик | Ключ | Назначение |
|---|---|---|
| `trip.events.v1` | `trip_id` | JSON `trip.completed` |
| `trip.commands.v1` | `driver_id` | JSON `CreateTripCommand` |
| `trip.commands.v1.dlq` | исходный ключ | исходное сообщение с причиной ошибки |

Событие содержит UUID `event_id`, идентичный в теле и заголовке; заголовки
`event_type`, `event_id`, `content-type`. В лабораторной 5 событие сохраняется
в outbox в транзакции завершения поездки и публикуется отдельным воркером.
Подробности гарантий доставки и повторов — ниже.

Группа `trip-service`: автокоммит отключён, до четырёх партиций обрабатываются
параллельно, внутри партиции порядок сохраняется. Inbox `processed_commands`
обновляется в одной транзакции с созданием поездки. Транзакционная advisory-блокировка
по ID команды сериализует конкурирующие повторы; уже обработанная команда
возвращает `duplicate`. Повтор не создаёт новую поездку.

Ошибка обработки → подтверждённая запись DLQ → commit исходного offset.
При недоступности брокера consumer ожидает восстановления записи DLQ или commit,
не вызывая обработчик команды повторно и не подтверждая последующие сообщения
этой партиции. HTTP и gRPC продолжают обслуживать запросы. При завершении процесса
неподтверждённое сообщение доступно следующему consumer.
DLQ сохраняет key/value/headers, добавляя `dlq.reason`, `dlq.error`,
`dlq.original_topic`, `dlq.original_partition`, `dlq.original_offset`, `dlq.occurred_at`.
Перезапуск между обработкой и commit может повторно доставить команду;
между записью DLQ и commit может появиться дубль DLQ.

При остановке gRPC использует `GracefulStop` с ограничением общим shutdown timeout;
consumer прекращает брать новые сообщения и завершает текущее в пределах таймаута.
Метрики публикации и обработки: `tripgo.events.published{result}`,
`tripgo.commands.consumed{result}`. gRPC использует OTel stats handler для метрик
и трейсов, interceptor для recover и структурированного логирования.

Метрики лабораторной 4: `rpc.server.duration`, `rpc.client.duration`,
`messaging.publish.duration`, `tripgo.events.published{event_type,result}`,
`tripgo.commands.consumed{result}`, `tripgo.consumer.lag`.
Успех обозначается `ok`, повтор команды — `duplicate`, передача в DLQ — `dlq`.
Lag запрашивается через Kafka Admin API по подтверждённым offset группы.
Вызовы Push Service логируются с gRPC-кодом и учитываются в клиентской гистограмме.

Компоненты: `internal/grpc/trip/<метод>`, `internal/consumer/tripcommands`,
`internal/usecase/trip/command`, `internal/repository/commands`, `internal/infra/kafka`.

Проверки: `make generate`, `make lint`, `make test`.
Интеграционный тест с уже запущенными PostgreSQL и Kafka:

```sh
LAB4_TEST_DATABASE_URL='postgres://USER:PASSWORD@HOST:PORT/DB?sslmode=disable' \
LAB4_TEST_BROKERS='HOST:PORT' \
go test -race -tags=integration -count=1 ./internal/consumer/tripcommands
```

Тест создаёт топики с уникальным префиксом и проверяет команду, повтор,
DLQ, последующую команду и событие завершения. Используйте отдельную тестовую БД.

## Устойчивость — лабораторная 5

Выбран вариант A, transactional outbox: поездка и событие о её завершении
фиксируются атомарно, поэтому недоступность Kafka не теряет событие.
`environment.toml` настроен на работу 5. Запуск: `tripgoctl environment start`,
`tripgoctl connect`, `make migrate`, `make run`.

### Повторы и лимит Push Service

Общий механизм `internal/infra/retry` используется Push Service и Kafka.
Экспоненциальная задержка: `initial × multiplier^attempt`, с множителем jitter
из `[1-jitter, 1+jitter]` и итоговым потолком `max`. Первая попытка без задержки;
`max_attempts` включает её. Таймер прерывается по отмене контекста.

| Переменная | Значение по умолчанию | Назначение |
|---|---|---|
| `PUSH_RETRY_MAX_ATTEMPTS` | `3` | Максимум сетевых попыток |
| `PUSH_BACKOFF_INITIAL` | `100ms` | Начальная задержка |
| `PUSH_BACKOFF_MAX` | `2s` | Потолок задержки с jitter |
| `PUSH_BACKOFF_MULTIPLIER` | `2` | Рост задержки |
| `PUSH_BACKOFF_JITTER` | `0.2` | Разброс ±20% |
| `PUSH_REQUEST_TIMEOUT` | `1s` | Таймаут одной попытки push |
| `PUSH_TASK_TIMEOUT` | `3s` | Общий бюджет задачи, включая ожидание и все попытки |
| `PUSH_RATE_LIMIT_RPS` | `20` | Пополнение токенов в секунду |
| `PUSH_RATE_LIMIT_BURST` | `40` | Вместимость token bucket |
| `BROKER_PUBLISH_TIMEOUT` | `5s` | Бюджет одной публикации outbox с повторами |
| `OUTBOX_POLL_INTERVAL` | `1s` | Период чтения outbox |
| `OUTBOX_BATCH_SIZE` | `100` | Максимум событий в пачке |

Ретраятся таймауты, HTTP 5xx/429 и gRPC `Unavailable`, `DeadlineExceeded`,
`ResourceExhausted`. HTTP 4xx, кроме 429, и постоянные gRPC-ошибки сразу
возвращаются вызывающему коду. `Retry-After` у HTTP 429 поддерживает секунды и
HTTP-date; его задержка заменяет backoff, но не отменяет общий дедлайн.
Идентификатор push-запроса одинаковый во всех попытках одной задачи.

Token bucket написан вручную и общий для всех воркеров. Каждая сетевая попытка,
включая повтор, расходует токен. При исчерпании лимита задача сразу отклоняется:
воркер освобождается, а сканер снова увидит поездку, если координаты всё ещё
устарели. Это не создаёт очередь ожидающих токен горутин. Все повторы ограничены
бюджетом задачи; таймаут отдельной попытки не продлевает общий дедлайн.

Метрики: `tripgo.retry.attempts{operation,outcome}` с исходами
`retry|success|exhausted`, `tripgo.ratelimit.decisions{operation,result}`
с решениями `allowed|throttled`. Отмена по общему дедлайну завершает задачу без
новой попытки и отражается в `tripgo.position_requests{result="error"}`.

### Transactional outbox

Миграция `00007_outbox_events.sql` создаёт таблицу и частичные индексы.
`finish.Usecase` через интерфейс `eventRecorder` записывает JSON события
в той же транзакции, что статус поездки и её история. Если вставка события
не удалась, завершение поездки откатывается. Оба транспорта используют этот usecase.
`event_id` создаётся один раз при записи и остаётся прежним при всех отправках.

`internal/worker/outbox` читает пачки через `FOR UPDATE SKIP LOCKED`.
Блокировки удерживаются до записи результата публикации. Подзапрос исключает
события, перед которыми у той же поездки есть неопубликованное событие:
другие реплики и отложенные повторы не нарушают порядок по поездке.
Независимые поездки могут обрабатываться разными репликами.

При подтверждении брокера устанавливается `published_at`. После ошибки
увеличивается `attempts`, сохраняются `last_error` и `next_attempt_at`.
Задержка вычисляется тем же backoff. Число быстрых попыток одной публикации
ограничено; сохранённое событие остаётся в outbox до успешной доставки и
повторяется следующими проходами. При пустом `BROKER_BROKERS` события также
сохраняются; publisher запускается после настройки адресов брокера.

Гарантия доставки — at-least-once. Если Kafka приняла сообщение, а процесс
упал до фиксации `published_at`, сообщение придёт снова с тем же `event_id`.
Потребителям нужна дедупликация по этому идентификатору. Таймаут отправки
также не доказывает, что Kafka не приняла сообщение. Внутренние повторы producer
отключены, повторами управляет общий backoff; один in-flight produce на брокер
сохраняет порядок при отключённой идемпотентности Kafka-клиента. При отмене во время
пачки транзакция откатывается; подтверждённые брокером события этой пачки также
могут прийти повторно. При штатном параллельном запуске реплик блокировки
исключают одновременную отправку одной строки.

Метрики: `tripgo.outbox.pending` — число ожидающих событий,
`tripgo.outbox.published{result="ok|error"}` — результаты отправок,
`tripgo.outbox.age` — возраст старейшего ожидающего события в секундах.
При остановке publisher отменяет сетевые операции и освобождает транзакционные
блокировки до закрытия пула БД.

### Проверка

```sh
make generate
make lint
make test TEST_COUNT=2
make test-integration
```

Backoff и лимитер проверяются с подменяемым временем (`testing/synctest` и
внедрённые часы), гонками и `goleak`. Тесты outbox автоматически поднимают
PostgreSQL через testcontainers. Для готовой отдельной БД можно задать
`TEST_DATABASE_URL`: тесты используют изолированные схемы и удаляют их после работы.

Проверка отключения Kafka использует только выделенный контейнер
`codex-lab5-kafka-check`, чтобы не останавливать рабочий брокер:

```sh
LAB5_TEST_BROKERS=localhost:19095 \
LAB5_TEST_KAFKA_CONTAINER=codex-lab5-kafka-check \
go test -race -tags=integration -run TestOutboxRealBrokerRecovery -v ./internal/worker/outbox
```

Проверка официальной push-заглушки сравнивает вызовы без защиты и с ней,
собирает метрики после `{"fail_rate":0.5,"latency_ms":2000}`, затем сбрасывает
оба параметра и проверяет восстановление. Адреса должны указывать на отдельный
тестовый экземпляр заглушки:

```sh
LAB5_PUSH_ADMIN_URL="$PUSH_ADMIN_URL" LAB5_PUSH_GRPC_ADDR="$PUSH_GRPC_ADDR" \
go test -race -tags=integration -run TestOfficialPushFaultInjection -v ./internal/gateway/push
```

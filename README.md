# Transaction Service (Double-Entry Ledger)

HTTP-сервис на Go и PostgreSQL с моделью двойной записи, пессимистичной блокировкой строк, идемпотентностью и JWT-аутентификацией. Спроектирован как финансовое ядро для работы за внешним BFF-слоем (например, Django).

## Ключевые гарантии

- **Двойная запись (Double-Entry):** каждая финансовая операция (`TRANSFER`, `DEPOSIT`) создаёт заголовок в `transactions` и парные проводки в `entries` (`-amount` списание, `+amount` зачисление) с инвариантом `SUM(amount) = 0`.
- **Точная работа с деньгами:** суммы и балансы хранятся в `BIGINT` (`int64`) в минорных единицах (копейки/центы); типы с плавающей точкой не используются.
- **Защита от deadlock при блокировках:** счета блокируются через `SELECT ... FOR UPDATE` в каноническом порядке по возрастанию UUID, с автоматическим retry при коде PostgreSQL `40P01` (`deadlock_detected`).
- **Относительное обновление баланса:** балансы изменяются атомарно (`balance = balance ± amount`) внутри одной SQL-транзакции и защищены ограничением `CHECK (balance >= 0)` для пользовательских счетов.
- **Идемпотентность:** запросы `POST /api/v1/transfers` и `POST /api/v1/deposits` с заголовком `Idempotency-Key` фиксируются в `idempotency_keys` (`UNIQUE (user_id, key)`) с каноническим SHA-256 `request_hash` (включающим тип операции `TRANSFER`/`DEPOSIT`), коротким lease для перехвата зависших `IN_PROGRESS`-ключей и fencing-проверкой по `expires_at`.
- **Аутентификация и контроль доступа:** stateless Access JWT (`HS256`), `bcrypt`-хеширование паролей (8–72 байта), защита `Login` от user enumeration и timing attack через предгенерированный `dummyHash`, проверка владельца счёта против IDOR, дополнительная защита `POST /api/v1/deposits` внутренним ключом `X-Admin-Key` (`subtle.ConstantTimeCompare`).
- **Неизменяемость на уровне БД:** триггеры PostgreSQL запрещают `UPDATE`/`DELETE` для `entries` (`trg_entries_immutable`) и изменение неизменяемых полей в `accounts` (`trg_accounts_immutable_fields`).

## Структура проекта

```text
.
├── cmd/api/main.go                     # Точка входа, настройка pgxpool, graceful shutdown
├── internal/
│   ├── config/config.go                # Загрузка конфигурации из .env и переменных окружения
│   ├── domain/
│   │   ├── errors.go                   # Доменные ошибки
│   │   └── models.go                   # Сущности и типизированные константы
│   ├── repository/
│   │   ├── repository.go               # pgxpool, идемпотентность, ExecuteTransfer, ExecuteDeposit
│   │   ├── auth.go                     # CreateUser, GetUserByEmail
│   │   └── accounts.go                 # CreateAccount (лимит 10 счетов), ListUserAccounts, keyset-история
│   ├── service/
│   │   ├── auth.go                     # Регистрация, логин, dummyHash, выпуск и проверка HS256 JWT
│   │   ├── ledger.go                   # Transfer, Deposit, вычисление request_hash, deadlock retry
│   │   └── accounts.go                 # Валидация валют/лимитов, кодирование/декодирование курсора
│   └── transport/
│       ├── handler.go                  # net/http маршруты, лимит тела (1 MiB), маппинг ошибок
│       ├── middleware.go               # authMiddleware (JWT -> context) и adminKeyMiddleware
│       └── dto/                        # HTTP-структуры запросов, ответов и единого формата ошибок
├── tests/
│   └── stress_test.py                  # Интеграционные, конкурентные и инвариантные тесты
├── 001_init.sql                        # Схема PostgreSQL, ограничения, индексы и триггеры
├── 002_entries_cursor_index.sql        # Индекс для keyset-пагинации и удаление дублирующего индекса
├── api_v1_expansion_plan.md            # Спецификация расширения API v1
├── double_entry_ledger_architecture.md # Архитектура ядра двойной записи
├── .env.example
└── go.mod
```

## Настройка базы данных

Требуется PostgreSQL 13+ (используется `gen_random_uuid()`).

Применить миграции последовательно:

```bash
psql "$DATABASE_URL" -f 001_init.sql
psql "$DATABASE_URL" -f 002_entries_cursor_index.sql
```

Таблицы в [001_init.sql](001_init.sql):
- `users` — учётные записи пользователей (`email` уникален и хранится строго в нижнем регистре).
- `accounts` — счета `USER` и `SYSTEM` (`ISSUANCE`, `FEES`) в валютах `USD`, `RUB`, `EUR`.
- `transactions` — заголовки операций (`TRANSFER`, `DEPOSIT`, `WITHDRAWAL`) и их статус.
- `entries` — неизменяемый журнал проводок (`amount <> 0`).
- `idempotency_keys` — ключи идемпотентности, кэшированный статус/тело ответа (`JSONB`) и `expires_at`.

Миграция [002_entries_cursor_index.sql](002_entries_cursor_index.sql) добавляет составной индекс `idx_entries_account_id_created_at_id (account_id, created_at DESC, id DESC)` для keyset-пагинации и удаляет перекрываемый индекс `idx_entries_account_id_created_at`.

## Локальный запуск

1. Скопировать шаблон окружения и заполнить значения:

```bash
cp .env.example .env
```

Переменные окружения:
- `DATABASE_URL` (обязательная) — DSN PostgreSQL.
- `JWT_SECRET` (обязательная, минимум 32 байта) — секрет подписи `HS256` JWT.
- `ADMIN_API_KEY` (обязательная, минимум 32 байта) — внутренний ключ доступа для `POST /api/v1/deposits` (`X-Admin-Key`).
- `JWT_TTL` (опционально, по умолчанию `24h`) — срок жизни Access JWT.
- `HTTP_ADDR` (опционально, по умолчанию `:8080`) — адрес HTTP-сервера.

2. Запустить сервер:

```bash
go run ./cmd/api
```

## Контракт ошибок

Все HTTP-ошибки возвращаются в едином JSON-формате:

```json
{
  "code": "INSUFFICIENT_FUNDS",
  "message": "insufficient funds"
}
```

Основные коды:
- `400 Bad Request`: `VALIDATION_ERROR`, `INVALID_INPUT`, `INVALID_AMOUNT`, `SAME_ACCOUNT`, `CURRENCY_MISMATCH`, `AMOUNT_OVERFLOW`
- `401 Unauthorized`: `UNAUTHORIZED`, `INVALID_CREDENTIALS`
- `403 Forbidden`: `FORBIDDEN`
- `404 Not Found`: `ACCOUNT_NOT_FOUND`, `USER_NOT_FOUND`
- `409 Conflict`: `EMAIL_ALREADY_EXISTS`, `ACCOUNT_NOT_ACTIVE`, `ACCOUNT_LIMIT_REACHED`, `INSUFFICIENT_FUNDS`, `IDEMPOTENCY_CONFLICT`, `IDEMPOTENCY_IN_PROGRESS`
- `413 Payload Too Large`: `REQUEST_TOO_LARGE`
- `503 Service Unavailable`: `DEADLOCK_RETRY_EXHAUSTED`, `SERVICE_UNAVAILABLE`
- `500 Internal Server Error`: `INTERNAL_ERROR`

## API

### `GET /health`

Проверяет доступность PostgreSQL через `pgxpool.Ping`.

- `200 OK`: `{"status":"ok"}`
- `503 Service Unavailable`: `{"code":"SERVICE_UNAVAILABLE","message":"database unavailable"}`

### `POST /api/v1/auth/register`

Регистрирует пользователя (`users`) и возвращает `user_id` и `access_token`. Email нормализуется к нижнему регистру, длина пароля — 8–72 байта.

- `201 Created`: `{"user_id":"...","access_token":"..."}`
- `409 Conflict`: `EMAIL_ALREADY_EXISTS`

### `POST /api/v1/auth/login`

Проверяет `email` и `password`, возвращает `user_id` и `access_token`.

- `200 OK`: `{"user_id":"...","access_token":"..."}`
- `401 Unauthorized`: `INVALID_CREDENTIALS`

### `POST /api/v1/accounts`

Создаёт активный `USER`-счёт с нулевым балансом в указанной валюте (`USD`, `RUB`, `EUR`). Требует `Authorization: Bearer <token>`. Ограничение: не более 10 не закрытых (`status <> 'CLOSED'`) счетов на пользователя (проверка сериализована через `SELECT ... FROM users FOR UPDATE`).

- `201 Created`: `{"id":"...","currency":"RUB","balance":0,"status":"ACTIVE","created_at":"..."}`
- `409 Conflict`: `ACCOUNT_LIMIT_REACHED`

### `GET /api/v1/accounts`

Возвращает список `USER`-счетов текущего пользователя. Требует `Authorization: Bearer <token>`.

- `200 OK`: `{"accounts":[{"id":"...","currency":"RUB","balance":0,"status":"ACTIVE","created_at":"..."}]}`

### `GET /api/v1/accounts/{id}/transactions`

Возвращает историю проводок по счёту с keyset-пагинацией (`limit` от 1 до 100, по умолчанию 20; `cursor` — base64-курсор `(created_at, entry_id)` с точностью `RFC3339Nano`). Требует `Authorization: Bearer <token>`, проверяет существование (`404 ACCOUNT_NOT_FOUND`) и владельца счёта (`403 FORBIDDEN`).

- `200 OK`: `{"items":[...],"limit":20,"has_more":true,"next_cursor":"..."}`

### `POST /api/v1/deposits`

Выполняет пополнение пользовательского счёта через двойную запись с системного счёта `SYSTEM`/`ISSUANCE` (создаётся лениво по валюте).

**Обязательные заголовки:**
- `X-Admin-Key`: значение `ADMIN_API_KEY`
- `Authorization: Bearer <token>`: JWT владельца целевого счёта
- `Idempotency-Key`: уникальный ключ операции

**Тело запроса:** `{"account_id":"...","amount":10000,"description":"topup"}`

- `201 Created`: `{"transaction_id":"...","type":"DEPOSIT","status":"COMPLETED","description":"...","created_at":"..."}`

### `POST /api/v1/transfers`

Выполняет перевод между двумя активными счетами типа `USER` в одной валюте.

**Обязательные заголовки:**
- `Authorization: Bearer <token>`
- `Idempotency-Key`
- `Content-Type: application/json`

**Пример запроса:**

```bash
curl -X POST http://localhost:8080/api/v1/transfers \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer <ACCESS_TOKEN>" \
  -H "Idempotency-Key: transfer-001" \
  -d '{
    "from_account_id": "22222222-2222-2222-2222-222222222222",
    "to_account_id": "33333333-3333-3333-3333-333333333333",
    "amount": 1500,
    "description": "Invoice payment"
  }'
```

- `201 Created`: возвращает `transaction_id`, `type`, `status`, `description`, `created_at`

## Тестирование

### Unit-тесты (Go)

```bash
go test -v ./cmd/... ./internal/...
```

Покрывают регистрацию/логин, нормализацию email, лимит 72 байта, защиту от подмены JWT-алгоритма, единый контракт ошибок, лимит 10 счетов, keyset-курсор, изоляцию `request_hash` между `TRANSFER`/`DEPOSIT` и проверку `X-Admin-Key`.

### Интеграционные и конкурентные тесты (Python)

В [tests/stress_test.py](tests/stress_test.py) реализован прогон на живой БД (`asyncio`, `httpx`, `psycopg`):

- **Deposits & Accounts:** проверка `X-Admin-Key` (`401`), IDOR на депозите и истории (`403`), идемпотентный replay и `IDEMPOTENCY_CONFLICT` (`409`), список счетов.
- **Edge Cases:** перевод самому себе (`400 SAME_ACCOUNT`), нулевая/отрицательная сумма (`400 INVALID_AMOUNT`), IDOR (`403 FORBIDDEN`), нормализация UUID в верхнем регистре (`201`).
- **Idempotency Flood:** 25 параллельных запросов с одним `Idempotency-Key` через прогрев пула и `asyncio.Barrier`.
- **Deadlock Stress:** встречные параллельные переводы `A -> B` и `B -> A` (50 одновременных запросов, 0 ошибок `500`/`503`, сохранение суммы `A + B`).
- **Race Condition (Double Spend):** 25 параллельных списаний полного баланса + полный обход истории по keyset-курсору без дублей.
- **Инварианты БД:** `accounts.balance >= 0` для `USER`, `SUM(entries.amount) = 0` по каждой транзакции и глобально, точное совпадение `accounts.balance` и суммы `entries`.

Запуск (при запущенном Go-сервере и заполненном `.env`):

```bash
python tests/stress_test.py --topup 10000
```

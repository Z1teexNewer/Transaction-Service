# Transaction Service (Double-Entry Ledger)

HTTP-сервис для денежных переводов между счетами на Go и PostgreSQL с моделью двойной записи, пессимистичной блокировкой строк и поддержкой идемпотентности.

## Ключевые гарантии

- **Двойная запись (Double-Entry):** каждый перевод создаёт заголовок в `transactions` и парные проводки в `entries` (`-amount` списание, `+amount` зачисление).
- **Точная работа с деньгами:** суммы и балансы хранятся в `BIGINT` (`int64`) в минорных единицах (копейки/центы); типы с плавающей точкой не используются.
- **Защита от deadlock при блокировках:** оба счёта блокируются через `SELECT ... FOR UPDATE` в каноническом порядке по возрастанию UUID, с автоматическим retry при коде PostgreSQL `40P01` (`deadlock_detected`).
- **Относительное обновление баланса:** балансы изменяются атомарно (`balance = balance ± amount`) внутри одной SQL-транзакции и защищены ограничением `CHECK (balance >= 0)` для пользовательских счетов.
- **Идемпотентность:** запросы с заголовком `Idempotency-Key` фиксируются в `idempotency_keys` (`UNIQUE (user_id, key)`) с каноническим SHA-256 `request_hash` (`409 Conflict` при подмене тела), коротким lease для перехвата зависших `IN_PROGRESS`-ключей и fencing-проверкой по `expires_at`.
- **Неизменяемость на уровне БД:** триггеры PostgreSQL запрещают `UPDATE`/`DELETE` для `entries` (`trg_entries_immutable`) и изменение неизменных полей в `accounts` (`trg_accounts_immutable_fields`).

## Структура проекта

```text
.
├── cmd/api/main.go                 # Точка входа, настройка pgxpool, graceful shutdown
├── internal/
│   ├── config/config.go            # Загрузка конфигурации из .env и переменных окружения
│   ├── domain/
│   │   ├── errors.go               # Доменные ошибки
│   │   └── models.go               # Сущности и типизированные константы
│   ├── repository/repository.go    # Инициализация pgxpool и SQL-логика переводов
│   ├── service/ledger.go           # Бизнес-правила и вычисление request_hash
│   └── transport/
│       ├── handler.go              # net/http маршруты, лимит тела запроса, маппинг ошибок
│       └── dto/                    # HTTP-структуры запросов и ответов
├── tests/
│   └── stress_test.py              # Конкурентные и инвариантные тесты (httpx + psycopg)
├── 001_init.sql                    # Схема PostgreSQL, ограничения, индексы и триггеры
├── double_entry_ledger_architecture.md
├── .env.example
└── go.mod
```

## Настройка базы данных

Требуется PostgreSQL 13+ (используется встроенная функция `gen_random_uuid()`).

Применить начальную миграцию:

```bash
psql "$DATABASE_URL" -f 001_init.sql
```

Таблицы в [001_init.sql](001_init.sql):
- `users` — учётные записи пользователей (`email` уникален и хранится строго в нижнем регистре).
- `accounts` — счета `USER` и `SYSTEM` (`ISSUANCE`, `FEES`) в валютах `USD`, `RUB`, `EUR`.
- `transactions` — заголовки операций (`TRANSFER`, `DEPOSIT`, `WITHDRAWAL`) и их статус.
- `entries` — неизменяемый журнал проводок (`amount <> 0`).
- `idempotency_keys` — ключи идемпотентности, кэшированный статус/тело ответа (`JSONB`) и `expires_at`.

## Локальный запуск

1. Скопировать шаблон окружения и указать строку подключения к PostgreSQL:

```bash
cp .env.example .env
```

Переменные окружения:
- `DATABASE_URL` (обязательная) — DSN PostgreSQL, например `postgres://postgres:postgres@localhost:5432/transaction_service?sslmode=disable`
- `HTTP_ADDR` (опционально, по умолчанию `:8080`) — адрес HTTP-сервера

2. Запустить сервер:

```bash
go run ./cmd/api
```

## API

### `GET /health`

Проверяет доступность PostgreSQL через `pgxpool.Ping`.

- `200 OK`: `{"status":"ok"}`
- `503 Service Unavailable`: `{"code":"SERVICE_UNAVAILABLE","message":"database unavailable"}`

### `POST /api/v1/transfers`

Выполняет перевод между двумя активными счетами типа `USER` в одной валюте.

**Обязательные заголовки:**
- `X-User-ID`: UUID отправителя (временный тестовый заголовок до подключения JWT middleware)
- `Idempotency-Key`: уникальный ключ клиента для безопасных повторов запроса
- `Content-Type: application/json`

**Пример запроса:**

```bash
curl -X POST http://localhost:8080/api/v1/transfers \
  -H "Content-Type: application/json" \
  -H "X-User-ID: 11111111-1111-1111-1111-111111111111" \
  -H "Idempotency-Key: transfer-001" \
  -d '{
    "from_account_id": "22222222-2222-2222-2222-222222222222",
    "to_account_id": "33333333-3333-3333-3333-333333333333",
    "amount": 1500,
    "description": "Invoice payment"
  }'
```

**Коды ответов:**
- `201 Created`: возвращает `transaction_id`, `type`, `status`, `description`, `created_at`
- `400 Bad Request`: невалидный JSON, невалидный UUID, пустые обязательные поля, сумма `<= 0`, переполнение баланса (`BIGINT`), перевод самому себе (`from == to`) или несовпадение валют
- `401 Unauthorized`: отсутствует заголовок `X-User-ID`
- `403 Forbidden`: счёт отправителя не принадлежит пользователю или попытка перевода с участием `SYSTEM`-счёта
- `404 Not Found`: пользователь или один из счетов не найден
- `409 Conflict`: недостаточно средств, счёт неактивен, запрос с этим `Idempotency-Key` ещё выполняется или параметры запроса не совпадают с сохранённым `request_hash`
- `413 Payload Too Large`: размер тела запроса превышает 1 MiB
- `503 Service Unavailable`: временный конфликт deadlock не разрешился после повторов

## Тестирование

В [tests/stress_test.py](tests/stress_test.py) реализованы интеграционные и конкурентные тесты на Python (`asyncio`, `httpx`, `psycopg`):

- **Edge Cases:** перевод самому себе (`400`), нулевая/отрицательная сумма (`400`), IDOR (`403`), нормализация UUID в верхнем регистре (`201`).
- **Idempotency Flood:** 25 параллельных запросов с одним `Idempotency-Key` через прогрев пула и `asyncio.Barrier` (ровно 1 списание, кэшированный replay и `409 Conflict` при подмене суммы).
- **Deadlock Stress:** встречные параллельные переводы `A -> B` и `B -> A` (50 одновременных запросов, 0 ошибок `500`/`503`, сохранение суммы `A + B`).
- **Race Condition (Double Spend):** 25 параллельных списаний полного баланса с разными ключами (проходит ровно 1 перевод, баланс не уходит в минус).
- **Инварианты БД:** после каждого теста проверяются `accounts.balance >= 0` для `USER`, `SUM(entries.amount) = 0` по каждой транзакции и по всей таблице, а также отсутствие рассинхрона между `accounts.balance` и `entries` (`LEFT JOIN`).

Запуск тестов (при запущенном Go-сервере и заполненных UUID в начале скрипта):

```bash
python tests/stress_test.py --topup 10000
```

## Текущие ограничения и дальнейшие шаги

- Заменить временный заголовок `X-User-ID` на JWT-аутентификацию (DTO уже заложены в `internal/transport/dto/auth.go`).
- Добавить HTTP-эндпоинты для регистрации пользователей, создания счетов, `DEPOSIT` и `WITHDRAWAL`.
- Добавить unit-тесты для Go-слоёв и фоновую очистку протухших записей `idempotency_keys`.

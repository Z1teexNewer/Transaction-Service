# Double-Entry Ledger — Архитектура и спецификация ядра

**Стек:** Go (`net/http`, `pgx/v5`), PostgreSQL (Storage & ACID), Python (`asyncio` + `httpx` + `psycopg` для конкурентных и инвариантных тестов).  
**Текущий этап:** Реализованы миграция `001_init.sql`, базовый HTTP/PostgreSQL-контур, транзакционная логика перевода (`Transfer`) и конкурентные тесты `tests/stress_test.py`.

---

## 1. Зафиксированные архитектурные решения (ADR)

### 1.1. Модель учета: Hybrid Double-Entry
* **Журнал проводок (`transactions` + `entries`):** каждый перевод создает 1 заголовок в `transactions` и минимум 2 неизменяемые проводки в `entries` (списание `-amount`, зачисление `+amount`).
* **Главный инвариант:** сумма всех проводок (`SUM(amount)`) в рамках одного `transaction_id` всегда равна `0`.
* **Материализованный баланс (`accounts.balance`):** хранится как кэш для чтения за `O(1)`, жесткой проверки `CHECK (balance >= 0)` на уровне БД и точки захвата блокировок (`SELECT ... FOR UPDATE`). Обновляется строго в одной SQL-транзакции с записью проводок.

### 1.2. Типы данных
* **Деньги:** `BIGINT` (`int64` в Go) в минорных единицах (копейки/центы). Типы с плавающей точкой (`FLOAT`/`DOUBLE`) запрещены.
* **Идентификаторы:** `UUID` (`gen_random_uuid()`).
* **Время:** `TIMESTAMPTZ`.
* **Тело кэшированных ответов:** `JSONB`.

### 1.3. Структура БД (5 таблиц, `001_init.sql`)
1. **`users`** — учетные записи пользователей (`email` уникален и строго в lowercase, запрет пустых строк через `BTRIM`). Денег не хранит.
2. **`accounts`** — банковские счета/кошельки (`USER` и `SYSTEM`).
   * Для `USER`: `owner_id IS NOT NULL`, `system_code IS NULL`, `balance >= 0`.
   * Для `SYSTEM`: `owner_id IS NULL`, `system_code IN ('ISSUANCE', 'FEES')`, баланс может уходить в минус (для эмиссии/пополнения).
   * Уникальность системных счетов гарантирована частичным индексом `UNIQUE (system_code, currency) WHERE system_code IS NOT NULL`.
3. **`transactions`** — заголовки финансовых операций (`TRANSFER`, `DEPOSIT`, `WITHDRAWAL`, статусы `PENDING`, `COMPLETED`, `FAILED`).
4. **`entries`** — неизменяемые проводки (`amount <> 0`, привязка к `transaction_id` и `account_id`).
5. **`idempotency_keys`** — защита от дублей (`UNIQUE (user_id, key)`, `request_hash`, статусы `IN_PROGRESS`, `COMPLETED`, `FAILED`, `expires_at > created_at`, обязательные `response_status`/`response_body` при `COMPLETED`).

### 1.4. Гарантии целостности и неизменяемости (уровень БД)
* **Защита связей:** на всех внешних ключах стоит `ON DELETE RESTRICT` — удаление пользователя, счета или транзакции с историей запрещено.
* **Immutability:**
  * Триггер `trg_entries_immutable` блокирует любые `UPDATE` и `DELETE` в таблице `entries`.
  * Триггер `trg_accounts_immutable_fields` запрещает менять неизменяемые поля счета (`id`, `owner_id`, `currency`, `type`, `system_code`, `created_at`).

### 1.5. Конкурентность и защита от дедлоков
* **Row-level lock:** блокируются только конкретные строки счетов через `SELECT ... FOR UPDATE`, не вся таблица.
* **Канонический порядок блокировок:** перед `SELECT ... FOR UPDATE` идентификаторы счетов (`from_account_id`, `to_account_id`) строго сортируются по возрастанию `ID`. Это исключает циклическое ожидание при встречных переводах.
* **Retry policy:** при получении кода ошибки PostgreSQL `40P01` (`deadlock_detected`) транзакция безопасно повторяется.

---

## 2. Поток данных перевода (Transfer Flow)

1. **Авторизация (HTTP/Middleware):** извлечение `user_id` из токена/сессии (защита от IDOR — проверять, что `from_account_id` принадлежит этому пользователю).
2. **Stateless-валидация (до открытия транзакции БД):**
   * `amount > 0`
   * `from_account_id != to_account_id`
   * Валидные UUID, непустой `Idempotency-Key`.
3. **Идемпотентность:**
   * Вычисление `request_hash` от параметров перевода.
   * Атомарная бронь/проверка записи в `idempotency_keys` по `(user_id, key)`.
   * При совпадении ключа и несовпадении `request_hash` — отказ (`409 Conflict` / `422`).
   * При совпадении ключа и статуса `COMPLETED` — возврат сохраненного ответа без повторного списания.
4. **Транзакция БД (`BEGIN` ... `COMMIT`):**
   * Блокировка строк обоих счетов (`SELECT ... FROM accounts WHERE id IN ($1, $2) ORDER BY id FOR UPDATE`).
   * Проверка по **свежим данным из блокировки**: оба счета существуют, статус `ACTIVE`, валюты совпадают, владелец `from_account_id == user_id`, `balance >= amount`.
   * Относительное обновление балансов (`balance = balance - $amount` и `balance = balance + $amount`) — запрещено перезаписывать абсолютным числом из памяти Go.
   * Запись заголовка в `transactions` и парных проводок (`-amount`, `+amount`) в `entries`.
   * Финализация записи в `idempotency_keys` (`COMPLETED` + `response_status` + `response_body`).
   * `COMMIT`.

---

## 3. Сценарии проверки конкурентности и граничных случаев

| # | Сценарий / сбой | Ожидаемая защита | Статус |
|---|---|---|---|
| 1 | **TOCTOU / Double Spend:** N параллельных списаний с одного счета на сумму, превышающую баланс | `SELECT ... FOR UPDATE` до проверки баланса + `CHECK (balance >= 0)` | Проверено (`tests/stress_test.py`) |
| 2 | **Deadlock:** встречные параллельные переводы `A -> B` и `B -> A` | Каноническая сортировка ID при блокировке + retry на `40P01` | Проверено (`tests/stress_test.py`) |
| 3 | **Replay / Double Click:** одновременные запросы с одним `Idempotency-Key` | `UNIQUE (user_id, key)` в `idempotency_keys` | Проверено (`tests/stress_test.py`) |
| 4 | **Key Reuse Tampering:** повтор `Idempotency-Key` с измененной суммой или получателем | Сверка SHA-256 `request_hash` | Проверено (`tests/stress_test.py`) |
| 5 | **Self-Transfer:** перевод самому себе (`from == to`) | Проверка `from != to` в сервисе и репозитории | Проверено (`tests/stress_test.py`) |
| 6 | **Invalid Input:** отрицательная или нулевая сумма, переполнение `int64` | Валидация суммы (`> 0`) + `CHECK (amount <> 0)` + маппинг `22003` | Проверено (`tests/stress_test.py`) |
| 7 | **IDOR / BOLA:** попытка списать деньги с чужого или системного `from_account_id` | Сверка `type = USER` и `account.owner_id == user_id` | Проверено (`tests/stress_test.py`) |

---

## 4. Осознанный техдолг (отложено на следующие итерации)

* **Кросс-валютность на уровне БД:** сейчас защита от перевода между разными валютами держится на уровне Go (конвертация планируется как две раздельные транзакции через системный обменный счет). Позже можно усилить составным FK `(account_id, currency)` в `entries`.
* **Инвариант `SUM(amount) = 0` на уровне БД:** сейчас гарантируется кодом репозитория. Позже вынести в `002_triggers.sql` через `CONSTRAINT TRIGGER ... DEFERRABLE INITIALLY DEFERRED`.
* **Стейт-машина `idempotency_keys` (2-шаговая модель):** перехват зависших `IN_PROGRESS` реализован через 1-минутный lease и fencing по `expires_at`; остаётся разделить политику кэширования для бизнес-ошибок (`4xx`) против технических сбоев (`5xx`) и при необходимости вынести `locked_until` отдельной колонкой.
* **Очистка протухших ключей:** фоновая джоба удаления записей из `idempotency_keys` по индексу `idx_idempotency_keys_expires_at`.

---

## 5. План работ

- [x] Схема БД и миграция `001_init.sql`
- [x] Структура Go-проекта (`config`, `domain`, `repository`, `service`, `transport`)
- [x] Реализация метода `Transfer` (`pgxpool`, `FOR UPDATE`, идемпотентность, `RequestHash`)
- [x] Интеграционный прогон и конкурентные тесты (`tests/stress_test.py`: `asyncio` + `httpx` + `psycopg`)
- [ ] JWT-аутентификация, эндпоинты `Deposit`/`Withdrawal`
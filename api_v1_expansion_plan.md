# План расширения Go API v1 (Auth, Accounts, History, Deposits)

Документ фиксирует архитектурные решения, контракты API, граничные случаи и поэтапный план доработки сервиса `transaction-service` для интеграции с внешним BFF-слоем (Django).

Архитектурная граница: Go-сервис является единственным владельцем таблицы `users`, процессов регистрации/аутентификации и выпуска/валидации JWT. Внешний BFF выступает только как HTTP-клиент.

---

## 1. Зафиксированные технические решения

### 1.1. Создание счетов
* **Выбранный подход:** регистрация (`POST /api/v1/auth/register`) создаёт только запись в таблице `users` без автоматического открытия счёта. Создание пользовательского счёта (`type = 'USER'`, `status = 'ACTIVE'`, `balance = 0`) выполняется отдельным защищённым запросом `POST /api/v1/accounts` с указанием валюты (`USD`, `RUB`, `EUR`).
* **Множественность и лимит счетов:** ограничение уникальности `(owner_id, currency)` в БД отсутствует — схема допускает наличие у одного пользователя нескольких счетов в одной валюте. Действует ограничение: не более 10 не закрытых (`status <> 'CLOSED'`) `USER`-счетов на одного пользователя; превышение возвращает `409 Conflict` (`ACCOUNT_LIMIT_REACHED`). Для защиты от гонки (TOCTOU) проверка и вставка выполняются в одной транзакции под `SELECT id FROM users WHERE id = $1 FOR UPDATE`.

### 1.2. Аутентификация и JWT
* **Выбранный подход:** stateless Access JWT (`HS256`), без Refresh Token и без серверной таблицы сессий.
* **Claims токена:** `sub` (`user_id` в формате UUID), `iat`, `exp`.
* **Конфигурация (`internal/config/config.go`, `.env.example`):**
  * `JWT_SECRET` — обязательная переменная окружения, минимальная длина 32 байта; при отсутствии или недостаточной длине сервис завершается с ошибкой на старте.
  * `JWT_TTL` — длительность жизни токена (например, `24h` по умолчанию).
  * `ADMIN_API_KEY` — обязательный внутренний ключ для административных/системных эндпоинтов (`POST /api/v1/deposits`), минимальная длина 32 байта; сверка заголовка `X-Admin-Key` выполняется через `crypto/subtle.ConstantTimeCompare`.
* **Middleware:** `AuthMiddleware` извлекает токен из заголовка `Authorization: Bearer <token>`, валидирует подпись и срок действия, после чего помещает `user_id` в `context.Context`. Заголовок `X-User-ID` удаляется из боевого кода.

### 1.3. Единый контракт ошибок (JSON)
Все HTTP-ошибки API возвращаются в едином формате:

```json
{
  "code": "INSUFFICIENT_FUNDS",
  "message": "insufficient funds"
}
```

* Поле `code` — стабильный машиночитаемый идентификатор в `UPPER_SNAKE_CASE` для однозначной классификации бизнес-ошибок и технических сбоев на стороне клиента.
* Поле `message` — краткое описание для логирования и диагностики.
* Базовый набор кодов:
  * `400`: `VALIDATION_ERROR`, `INVALID_AMOUNT`, `SAME_ACCOUNT`, `CURRENCY_MISMATCH`, `AMOUNT_OVERFLOW`, `INVALID_INPUT`
  * `401`: `UNAUTHORIZED`, `INVALID_CREDENTIALS`
  * `403`: `FORBIDDEN`
  * `404`: `ACCOUNT_NOT_FOUND`, `USER_NOT_FOUND`
  * `409`: `EMAIL_ALREADY_EXISTS`, `ACCOUNT_NOT_ACTIVE`, `ACCOUNT_LIMIT_REACHED`, `INSUFFICIENT_FUNDS`, `IDEMPOTENCY_CONFLICT`, `IDEMPOTENCY_IN_PROGRESS`
  * `413`: `REQUEST_TOO_LARGE`
  * `503`: `DEADLOCK_RETRY_EXHAUSTED`, `SERVICE_UNAVAILABLE`
  * `500`: `INTERNAL_ERROR`
* Все существующие места с полем `"error"` (`internal/transport/dto/error.go`, `internal/transport/handler.go`, документация `README.md`) подлежат синхронному обновлению.

### 1.4. История операций и пагинация
* **Endpoint:** `GET /api/v1/accounts/{id}/transactions`.
* **Выбранный подход:** keyset/cursor-пагинация.
* **Параметры запроса:**
  * `limit` — количество записей (по умолчанию `20`, максимум `100`).
  * `cursor` — непрозрачный base64-курсор, кодирующий пару `(created_at, entry_id)` последней возвращённой записи с точностью `time.RFC3339Nano` (или отсутствие параметра для первой страницы).
* **Сортировка и индекс:** выборка из `entries JOIN transactions` по `account_id` с сортировкой `ORDER BY e.created_at DESC, e.id DESC`, запрашивается `limit + 1` строк для вычисления `has_more` и `next_cursor` без выполнения `COUNT(*)`.
* **Миграция индекса:** для стабильной keyset-пагинации при совпадении `created_at` добавляется индекс `idx_entries_account_id_created_at_id (account_id, created_at DESC, id DESC)`, а перекрываемый им индекс `idx_entries_account_id_created_at` удаляется (`DROP INDEX IF EXISTS`) в той же миграции.
* **Формат элемента:** `entry_id`, `transaction_id`, `type`, `status`, `amount` (знаковое значение: списание `< 0`, зачисление `> 0`), `description`, `created_at`.

### 1.5. Пополнение счёта (`POST /api/v1/deposits`)
* **Доступ и авторизация:** двойная защита — обязательный внутренний заголовок `X-Admin-Key` (проверка через `adminKeyMiddleware` и `subtle.ConstantTimeCompare`) совместно с пользовательским `Authorization: Bearer <JWT>` (`authMiddleware`). `user_id` извлекается из JWT, проверяется владение `toAcc.OwnerID == userID`, а ключ идемпотентности привязывается к этому `user_id`.
* **Выбранный подход:** двойная запись через системный счёт `SYSTEM` / `ISSUANCE` с ленивой инициализацией строки системного счёта.
* **Механика системного счёта:**
  1. Проверка/получение валюты целевого пользовательского счёта.
  2. Ленивое создание системного счёта для этой валюты:
     ```sql
     INSERT INTO accounts (owner_id, currency, balance, type, system_code, status)
     VALUES (NULL, $1, 0, 'SYSTEM', 'ISSUANCE', 'ACTIVE')
     ON CONFLICT (system_code, currency) WHERE system_code IS NOT NULL DO NOTHING
     ```
  3. Получение `id` системного счёта и каноническая блокировка обоих счетов (`WHERE id IN ($1, $2) ORDER BY id ASC FOR UPDATE`).
  4. Дебет `ISSUANCE` (`-amount`), кредит пользовательского счёта (`+amount`), создание `transactions` (`type = 'DEPOSIT'`, `status = 'COMPLETED'`) и двух записей в `entries`.
* **Идемпотентность:** обязательный заголовок `Idempotency-Key`, обработка через общую стейт-машину `idempotency_keys`.

---

## 2. Обязательные граничные случаи (Edge Cases)

1. **Нормализация email и конфликт уникальности:** перед валидацией и сохранением выполняется `strings.ToLower(strings.TrimSpace(email))` (согласовано с `chk_users_email_lowercase`). Ошибка PostgreSQL `23505` по ограничению `uq_users_email` маппится в `409 Conflict` (`EMAIL_ALREADY_EXISTS`).
2. **Защита от перебора учётных записей (user enumeration и timing attack):** при логине несуществующий email и неверный пароль возвращают одинаковый ответ `401 Unauthorized` с кодом `INVALID_CREDENTIALS`. Для выравнивания времени ответа при инициализации `AuthService` генерируется `dummyHash` с тем же `bcrypt.DefaultCost`, и при `ErrUserNotFound` выполняется фиктивное сравнение `bcrypt.CompareHashAndPassword`.
3. **Хеширование пароля (`bcrypt`):** используется `golang.org/x/crypto/bcrypt` (cost 10–12). Валидация длины пароля ограничивает вход диапазоном 8–72 байта с учётом технического лимита `bcrypt`.
4. **Изоляция `Idempotency-Key` между операциями:** в вычисление `request_hash` включается поле `operation` (`TRANSFER` / `DEPOSIT`), чтобы повторное использование одного ключа на разных эндпоинтах гарантированно приводило к `IDEMPOTENCY_CONFLICT`, а не к ложному кэш-хиту.
5. **Конкурентность и проверки в `ExecuteDeposit`:** блокировка `ISSUANCE` и пользовательского счёта выполняется в каноническом порядке `ORDER BY id ASC FOR UPDATE`. Под блокировкой проверяются: `toAcc.Type == USER`, `toAcc.OwnerID == userID`, `toAcc.Status == ACTIVE`, `issuanceAcc.Status == ACTIVE`, `amount > 0`.
6. **Чистый рефакторинг идемпотентности:** общая механика резервирования, reclaim, fencing и завершения записи в `idempotency_keys` выносится из `ExecuteTransfer` в переиспользуемый helper внутри `internal/repository/repository.go`. Рефакторинг выполняется строго без изменения существующего поведения и без модификации логики стейт-машины.
7. **Защита от IDOR в истории операций:** перед чтением проводок проверяется существование счёта (`404 ACCOUNT_NOT_FOUND`) и принадлежность текущему пользователю (`owner_id == user_id` из JWT; при несовпадении — `403 FORBIDDEN`).
8. **Валидация JWT-алгоритма:** при разборе токена выполняется строгая проверка метода подписи (`*jwt.SigningMethodHMAC`) для исключения атак с подменой алгоритма (`alg=none` и аналоги).
9. **Повторный ответ из кэша идемпотентности:** при попадании в завершённую запись (`COMPLETED`) клиенту возвращается сохранённый `response_status` и тело ответа без повторного выполнения финансовой операции.

---

## 3. Пошаговый план внедрения

### Этап 1. Единый контракт ошибок + Auth / JWT Middleware
1. **Конфигурация и доменные ошибки:**
   * Добавить `JWTSecret` (проверка `len >= 32`) и `JWTTTL` в `internal/config/config.go` и `.env.example`.
   * Добавить доменные ошибки `ErrEmailAlreadyExists`, `ErrInvalidCredentials`, `ErrUnauthorized` в `internal/domain/errors.go`.
2. **Контракт ошибок:**
   * Обновить `internal/transport/dto/error.go` (`Code`, `Message`).
   * Перевести `writeError`, `writeDomainError` и валидацию в `internal/transport/handler.go` на новый формат с машиночитаемыми кодами.
   * Проверить и обновить упоминания старого ключа `"error"` в `README.md`.
3. **Зависимости и слой Auth:**
   * Подключить `golang.org/x/crypto` и `github.com/golang-jwt/jwt/v5`.
   * Реализовать в репозитории:
     * `CreateUser` (создание пользователя в `users`);
     * `GetUserByEmail`.
   * Реализовать `AuthService` (регистрация, логин, выпуск и проверка JWT).
   * Добавить `AuthMiddleware` с передачей `user_id` через `context.Context`.
   * Зарегистрировать `POST /api/v1/auth/register` и `POST /api/v1/auth/login`.
4. **Переключение `POST /api/v1/transfers`:**
   * Удалить чтение временного заголовка `X-User-ID`, обернуть маршрут в `AuthMiddleware` и извлекать `user_id` из контекста.

### Этап 2. Счета и история операций
1. **Индекс для keyset-пагинации:**
   * Добавить миграцию `002_entries_cursor_index.sql` с индексом `idx_entries_account_id_created_at_id ON entries (account_id, created_at DESC, id DESC)`.
2. **Создание и чтение счетов:**
   * Реализовать `CreateAccount(ctx, userID, currency)` и `ListUserAccounts(ctx, userID)` в репозитории и сервисе (только счета с `type = 'USER'` и `owner_id = userID`).
   * Добавить DTO и защищённые `AuthMiddleware` маршруты `POST /api/v1/accounts` и `GET /api/v1/accounts` (поля ответа: `id`, `currency`, `balance`, `status`, `created_at`).
3. **История операций:**
   * Реализовать `ListAccountTransactions(ctx, userID, accountID, cursor, limit)` с проверкой существования счёта и владельца (защита от IDOR).
   * Реализовать кодирование/декодирование и валидацию курсора `(created_at, id)`.
   * Добавить DTO и маршрут `GET /api/v1/accounts/{id}/transactions`.

### Этап 3. Пополнение счёта (`Deposits`), рефакторинг идемпотентности и тесты
1. **Чистый рефакторинг идемпотентности:**
   * Вынести логику работы с `idempotency_keys` из `ExecuteTransfer` в общий внутренний helper репозитория без изменения поведения.
   * Добавить поле `operation` в структуру расчёта `request_hash` (`TRANSFER` / `DEPOSIT`).
2. **Реализация `POST /api/v1/deposits`:**
   * Реализовать `ExecuteDeposit` в репозитории: ленивое создание `SYSTEM`/`ISSUANCE` по валюте, каноническая блокировка `ORDER BY id ASC FOR UPDATE`, двойная запись (`-amount` на `ISSUANCE`, `+amount` на счёт пользователя), финализация `idempotency_keys` в той же транзакции.
   * Добавить метод `Deposit` в `LedgerService` (с deadlock retry policy аналогично `Transfer`).
   * Добавить `ADMIN_API_KEY` в конфигурацию и `adminKeyMiddleware` для проверки `X-Admin-Key`.
   * Добавить DTO и защищённый `adminKeyMiddleware` + `authMiddleware` маршрут `POST /api/v1/deposits`.
3. **Обновление тестов и проверка инвариантов:**
   * Обновить `tests/stress_test.py` для работы через JWT (`Authorization: Bearer ...`) вместо `X-User-ID`.
   * Проверить сценарии: регистрация/логин, защита от IDOR, keyset-пагинация, пополнение с `Idempotency-Key`, конкурентные переводы и инварианты двойной записи (`SUM(entries.amount) = 0`, совпадение `accounts.balance` с суммой проводок).

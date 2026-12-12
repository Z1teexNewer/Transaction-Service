BEGIN;

CREATE TABLE users (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username    VARCHAR(100) NOT NULL,
    email       VARCHAR(255) NOT NULL,
    passhash    TEXT NOT NULL,
    is_verified BOOLEAN NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT uq_users_email UNIQUE (email),
    CONSTRAINT chk_users_email_lowercase CHECK (email = LOWER(email)),
    CONSTRAINT chk_users_username_not_blank CHECK (BTRIM(username) <> ''),
    CONSTRAINT chk_users_email_not_blank CHECK (BTRIM(email) <> ''),
    CONSTRAINT chk_users_passhash_not_blank CHECK (BTRIM(passhash) <> '')
);

CREATE TABLE accounts (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    owner_id    UUID REFERENCES users(id) ON DELETE RESTRICT,
    currency    CHAR(3) NOT NULL,
    balance     BIGINT NOT NULL DEFAULT 0,
    type        VARCHAR(16) NOT NULL,
    system_code VARCHAR(16),
    status      VARCHAR(16) NOT NULL DEFAULT 'ACTIVE',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT chk_accounts_currency CHECK (currency IN ('USD', 'RUB', 'EUR')),
    CONSTRAINT chk_accounts_type CHECK (type IN ('USER', 'SYSTEM')),
    CONSTRAINT chk_accounts_system_code CHECK (
        (type = 'USER' AND system_code IS NULL)
        OR
        (type = 'SYSTEM' AND system_code IN ('ISSUANCE', 'FEES'))
        ),
    CONSTRAINT chk_accounts_status CHECK (status IN ('ACTIVE', 'FROZEN', 'CLOSED')),
    CONSTRAINT chk_accounts_type_owner_balance CHECK (
        (type = 'USER' AND owner_id IS NOT NULL AND balance >= 0)
        OR
        (type = 'SYSTEM' AND owner_id IS NULL)
    )
);

CREATE TABLE transactions (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    type        VARCHAR(32) NOT NULL,
    status      VARCHAR(16) NOT NULL DEFAULT 'PENDING',
    description TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT chk_transactions_status CHECK (status IN ('PENDING', 'COMPLETED', 'FAILED')),
    CONSTRAINT chk_transactions_type CHECK (type IN ('TRANSFER', 'DEPOSIT', 'WITHDRAWAL')),
    CONSTRAINT chk_transactions_type_not_blank CHECK (BTRIM(type) <> '')
);

CREATE TABLE entries (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    transaction_id UUID NOT NULL REFERENCES transactions(id) ON DELETE RESTRICT,
    account_id     UUID NOT NULL REFERENCES accounts(id) ON DELETE RESTRICT,
    amount         BIGINT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT chk_entries_amount_nonzero CHECK (amount <> 0)
);

CREATE TABLE idempotency_keys (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id         UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    key             VARCHAR(255) NOT NULL,
    request_hash    VARCHAR(64) NOT NULL,
    status          VARCHAR(16) NOT NULL DEFAULT 'IN_PROGRESS',
    response_status INT,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL,

    CONSTRAINT uq_idempotency_keys_user_key UNIQUE (user_id, key),
    CONSTRAINT chk_idempotency_keys_status CHECK (status IN ('IN_PROGRESS', 'COMPLETED', 'FAILED')),
    CONSTRAINT chk_idempotency_keys_key_not_blank CHECK (BTRIM(key) <> ''),
    CONSTRAINT chk_idempotency_keys_request_hash_not_blank CHECK (BTRIM(request_hash) <> ''),
    CONSTRAINT chk_idempotency_keys_expires_after_created CHECK (expires_at > created_at),
    CONSTRAINT chk_idempotency_keys_completed_response CHECK (
        status <> 'COMPLETED' OR (response_status IS NOT NULL AND response_body IS NOT NULL)
    )
);

CREATE INDEX idx_accounts_owner_id
    ON accounts (owner_id)
    WHERE owner_id IS NOT NULL;

CREATE INDEX idx_entries_transaction_id
    ON entries (transaction_id);

CREATE INDEX idx_entries_account_id_created_at
    ON entries (account_id, created_at DESC);

CREATE INDEX idx_idempotency_keys_expires_at
    ON idempotency_keys (expires_at);

CREATE UNIQUE INDEX idx_accounts_system_code_currency
    ON accounts (system_code, currency)
    WHERE system_code IS NOT NULL;

CREATE OR REPLACE FUNCTION prevent_entries_mutation()
RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'entries table is immutable: % is not allowed', TG_OP;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_entries_immutable
    BEFORE UPDATE OR DELETE ON entries
    FOR EACH STATEMENT
    EXECUTE FUNCTION prevent_entries_mutation();

CREATE OR REPLACE FUNCTION prevent_accounts_immutable_fields_update()
RETURNS TRIGGER AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.owner_id IS DISTINCT FROM OLD.owner_id
        OR NEW.currency IS DISTINCT FROM OLD.currency
        OR NEW.type IS DISTINCT FROM OLD.type
        OR NEW.system_code IS DISTINCT FROM OLD.system_code
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
    THEN
        RAISE EXCEPTION 'immutable fields of accounts cannot be modified';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_accounts_immutable_fields
    BEFORE UPDATE ON accounts
    FOR EACH ROW
    EXECUTE FUNCTION prevent_accounts_immutable_fields_update();

COMMIT;
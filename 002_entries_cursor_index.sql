BEGIN;

CREATE INDEX IF NOT EXISTS idx_entries_account_id_created_at_id
    ON entries (account_id, created_at DESC, id DESC);

DROP INDEX IF EXISTS idx_entries_account_id_created_at;

COMMIT;

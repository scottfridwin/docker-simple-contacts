ALTER TABLE sync_record_links ADD COLUMN needs_tag boolean NOT NULL DEFAULT false;

CREATE TABLE sync_pull_failures (
    sync_account_id uuid NOT NULL REFERENCES sync_accounts(id) ON DELETE CASCADE,
    remote_id text NOT NULL,
    needs_tag boolean NOT NULL DEFAULT false,
    last_error text NOT NULL,
    first_failed_at timestamptz NOT NULL DEFAULT now(),
    last_attempted_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (sync_account_id, remote_id)
);

CREATE INDEX idx_sync_pull_failures_retry ON sync_pull_failures (sync_account_id, last_attempted_at);

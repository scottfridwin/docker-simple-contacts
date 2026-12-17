CREATE TABLE sync_pending_memberships (
    sync_account_id uuid NOT NULL REFERENCES sync_accounts(id) ON DELETE CASCADE,
    person_id uuid NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
    contact_synced boolean NOT NULL DEFAULT false,
    PRIMARY KEY (sync_account_id, person_id)
);

CREATE INDEX idx_sync_pending_memberships_person_id ON sync_pending_memberships (person_id);

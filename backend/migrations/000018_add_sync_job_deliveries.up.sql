CREATE TABLE sync_job_deliveries (
    job_id UUID NOT NULL REFERENCES sync_jobs(id) ON DELETE CASCADE,
    sync_account_id UUID NOT NULL REFERENCES sync_accounts(id) ON DELETE CASCADE,
    PRIMARY KEY (job_id, sync_account_id)
);

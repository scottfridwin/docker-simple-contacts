ALTER TABLE sync_record_links
    ADD COLUMN baseline JSONB,
    ADD COLUMN baseline_revision BIGINT NOT NULL DEFAULT 0,
    ADD CONSTRAINT sync_record_links_baseline_object CHECK (baseline IS NULL OR jsonb_typeof(baseline) = 'object');

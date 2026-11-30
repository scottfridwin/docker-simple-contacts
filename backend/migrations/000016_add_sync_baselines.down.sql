ALTER TABLE sync_record_links
    DROP CONSTRAINT sync_record_links_baseline_object,
    DROP COLUMN baseline_revision,
    DROP COLUMN baseline;

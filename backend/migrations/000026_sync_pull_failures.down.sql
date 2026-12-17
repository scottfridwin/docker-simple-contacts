DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM sync_pull_failures)
       OR EXISTS (SELECT 1 FROM sync_record_links WHERE needs_tag) THEN
        RAISE EXCEPTION 'cannot discard pending pull failures';
    END IF;
END $$;

DROP TABLE sync_pull_failures;
ALTER TABLE sync_record_links DROP COLUMN needs_tag;

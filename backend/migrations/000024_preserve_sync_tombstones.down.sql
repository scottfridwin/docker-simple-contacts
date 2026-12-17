DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM sync_jobs j LEFT JOIN persons p ON p.id = j.person_id WHERE p.id IS NULL)
       OR EXISTS (SELECT 1 FROM sync_record_links l LEFT JOIN persons p ON p.id = l.person_id WHERE p.id IS NULL) THEN
        RAISE EXCEPTION 'cannot restore person foreign keys while sync tombstones exist';
    END IF;
END $$;

ALTER TABLE sync_jobs ADD CONSTRAINT sync_jobs_person_id_fkey FOREIGN KEY (person_id) REFERENCES persons(id) ON DELETE CASCADE;
ALTER TABLE sync_record_links ADD CONSTRAINT sync_record_links_person_id_fkey FOREIGN KEY (person_id) REFERENCES persons(id) ON DELETE CASCADE;

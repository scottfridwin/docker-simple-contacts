DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM sync_pending_memberships) THEN
        RAISE EXCEPTION 'cannot discard pending membership syncs';
    END IF;
END $$;

DROP TABLE sync_pending_memberships;

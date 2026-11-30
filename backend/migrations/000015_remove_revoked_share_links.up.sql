DELETE FROM sync_record_links l
USING sync_accounts a, persons p
WHERE l.sync_account_id = a.id
  AND l.person_id = p.id
  AND a.owner_id IS NOT NULL
  AND p.owner_id IS NOT NULL
  AND a.owner_id <> p.owner_id
  AND NOT EXISTS (
    SELECT 1 FROM person_shares s
    WHERE s.person_id = p.id AND s.shared_with_user_id = a.owner_id
  );

UPDATE persons
SET display_name =
    (
        CASE
            WHEN NULLIF(BTRIM(display_name_override), '') IS NOT NULL
                THEN BTRIM(display_name_override)
            WHEN NULLIF(BTRIM(nickname), '') IS NOT NULL
                AND (
                    NULLIF(BTRIM(first_name), '') IS NOT NULL
                    OR NULLIF(BTRIM(last_name), '') IS NOT NULL
                )
                THEN CONCAT_WS(' ', NULLIF(BTRIM(nickname), ''), NULLIF(BTRIM(last_name), ''))
            WHEN NULLIF(BTRIM(first_name), '') IS NOT NULL
                OR NULLIF(BTRIM(last_name), '') IS NOT NULL
                THEN CONCAT_WS(
                    ' ',
                    NULLIF(BTRIM(first_name), ''),
                    NULLIF(BTRIM(last_name), ''),
                    NULLIF(BTRIM(suffix), '')
                )
            ELSE COALESCE(NULLIF(BTRIM(organization->>'name'), ''), '')
        END
    )
    ||
    CASE
        WHEN NULLIF(BTRIM(annotation), '') IS NOT NULL
            THEN ' (' || BTRIM(annotation) || ')'
        ELSE ''
    END;

UPDATE sync_accounts
SET sync_cursor = '', last_synced_at = NULL
WHERE provider = 'google';

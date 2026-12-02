UPDATE persons
SET display_name =
    (
        CASE
            WHEN NULLIF(BTRIM(display_name_override), '') IS NOT NULL
                THEN BTRIM(display_name_override)
                    || CASE
                        WHEN NULLIF(BTRIM(suffix), '') IS NOT NULL THEN ' ' || BTRIM(suffix)
                        ELSE ''
                    END
            ELSE
                CASE
                    WHEN NULLIF(BTRIM(CONCAT_WS(
                        ' ',
                        NULLIF(first_name, ''),
                        NULLIF(array_to_string(middle_names, ' '), ''),
                        NULLIF(last_name, '')
                    )), '') IS NOT NULL
                        THEN
                            BTRIM(CONCAT_WS(
                                ' ',
                                NULLIF(first_name, ''),
                                NULLIF(array_to_string(middle_names, ' '), ''),
                                NULLIF(last_name, '')
                            ))
                            || CASE
                                WHEN COALESCE(last_name, '') = ''
                                    AND NULLIF(BTRIM(suffix), '') IS NOT NULL
                                    THEN ' (' || BTRIM(suffix) || ')'
                                ELSE ''
                            END
                    ELSE COALESCE(NULLIF(BTRIM(organization->>'name'), ''), '')
                END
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

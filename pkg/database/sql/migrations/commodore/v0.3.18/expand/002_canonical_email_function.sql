-- The mailbox an address delivers to, for duplicate signup detection: lowercase,
-- Gmail's ignored dots and googlemail.com alias, and the +tag of providers that
-- deliver every +tag to the base mailbox. NULL for a value without a domain.
CREATE OR REPLACE FUNCTION commodore.canonical_email(address TEXT) RETURNS TEXT
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT CASE
        WHEN parts.domain = '' THEN NULL
        WHEN parts.domain IN ('gmail.com', 'googlemail.com')
            THEN replace(split_part(parts.local, '+', 1), '.', '') || '@gmail.com'
        WHEN parts.domain IN ('outlook.com', 'hotmail.com', 'live.com', 'msn.com', 'icloud.com', 'me.com', 'mac.com',
                              'fastmail.com', 'fastmail.fm', 'proton.me', 'protonmail.com', 'protonmail.ch', 'pm.me')
            THEN split_part(parts.local, '+', 1) || '@' || parts.domain
        ELSE parts.local || '@' || parts.domain
    END
    FROM (SELECT lower(split_part(btrim(address), '@', 1)) AS local,
                 lower(split_part(btrim(address), '@', 2)) AS domain) AS parts
$$;

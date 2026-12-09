-- A fixed chapter interval lies within pkg/dvrpolicy's chapter bounds: at least
-- 24 s, the longest segment a recording is cut into, and at most 259200 s, the
-- platform's 72 h DVR horizon.
ALTER TABLE commodore.streams
    DROP CONSTRAINT IF EXISTS chk_streams_chapter_interval;
ALTER TABLE commodore.streams
    ADD CONSTRAINT chk_streams_chapter_interval
    CHECK (
        dvr_chapter_mode IS DISTINCT FROM 'fixed_interval'
        OR (dvr_chapter_interval_seconds IS NOT NULL
            AND dvr_chapter_interval_seconds >= 24
            AND dvr_chapter_interval_seconds <= 259200)
    ) NOT VALID;

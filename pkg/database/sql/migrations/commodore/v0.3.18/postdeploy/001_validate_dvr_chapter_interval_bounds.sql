-- A saved fixed interval longer than 72 h records 72 h chapters from the next
-- broadcast, the longest a chapter can span.
UPDATE commodore.streams
SET dvr_chapter_interval_seconds = 259200
WHERE dvr_chapter_mode = 'fixed_interval'
  AND dvr_chapter_interval_seconds > 259200;

ALTER TABLE commodore.streams
    VALIDATE CONSTRAINT chk_streams_chapter_interval;

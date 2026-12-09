-- An operator reset moves a failed chapter back to 'closed' and records its
-- finalize_attempts here. The finalize retry budget counts only the attempts
-- above this value, so finalize_attempts stays a monotonic dispatch identity.
ALTER TABLE foghorn.dvr_chapters
    ADD COLUMN IF NOT EXISTS finalize_attempts_at_reset INTEGER NOT NULL DEFAULT 0;

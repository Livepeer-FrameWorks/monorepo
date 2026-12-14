-- The highest ledger sequence among the segments a chapter's finalize attempt
-- sent. The reclaim sweep deletes only segments its finalized artifact holds;
-- a segment recorded after the dispatch has a higher sequence. Chapters
-- finalized before this column existed keep NULL.
ALTER TABLE foghorn.dvr_chapters ADD COLUMN IF NOT EXISTS source_max_sequence BIGINT;

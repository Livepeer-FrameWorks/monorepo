-- The ledger sequences of the segments in a chapter's range that its finalize
-- attempt left out because they had not reached storage or were lost. The
-- finalized artifact lacks them even when they lie inside its media span, so
-- the reclaim sweep keeps them and a chapter whose omitted segment later
-- reaches storage is finalized again.
ALTER TABLE foghorn.dvr_chapters ADD COLUMN IF NOT EXISTS source_omitted_sequences BIGINT[] NOT NULL DEFAULT '{}';

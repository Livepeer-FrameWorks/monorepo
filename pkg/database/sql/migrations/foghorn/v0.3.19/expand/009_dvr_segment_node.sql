-- The node whose disk holds a DVR segment that has not reached storage: the
-- node that recorded it, or the node that last offered it again. Proof that
-- such a segment can no longer arrive asks about this node. Rows recorded
-- before this column existed keep NULL.
ALTER TABLE foghorn.dvr_segments ADD COLUMN IF NOT EXISTS node_id TEXT;

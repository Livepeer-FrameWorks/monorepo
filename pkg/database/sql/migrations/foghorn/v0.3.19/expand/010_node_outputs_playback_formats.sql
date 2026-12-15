-- The typed playback format catalog a node's sidecar reported with its
-- outputs, as protojson. NULL when the sidecar sends none; Foghorn then
-- converts the stored outputs instead.
ALTER TABLE foghorn.node_outputs ADD COLUMN IF NOT EXISTS playback_formats JSONB;

-- Viewer connect rows carry the page's host and path and the request's
-- User-Agent, so abuse review can tell IPTV apps and pirate embeds apart from
-- the tenant's own player. Rows written before stay empty.
ALTER TABLE periscope.viewer_connection_events
    ADD COLUMN IF NOT EXISTS referrer String DEFAULT '' AFTER ingest_id,
    ADD COLUMN IF NOT EXISTS user_agent String DEFAULT '' AFTER referrer;

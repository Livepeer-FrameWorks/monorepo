-- Foghorn records blocked_destination when it refuses a target whose host is
-- on the platform blocklist. Without it here every retry of that status fails.
ALTER TABLE foghorn.push_target_status_outbox
    DROP CONSTRAINT IF EXISTS ck_foghorn_push_target_status_outbox_reason;
ALTER TABLE foghorn.push_target_status_outbox
    ADD CONSTRAINT ck_foghorn_push_target_status_outbox_reason
    CHECK (reason_code IN ('unspecified', 'connected', 'completed', 'destination_rejected', 'network_error', 'process_error', 'capacity_exhausted', 'configuration_error', 'edge_upgrade_required', 'media_selection_failed', 'blocked_destination', 'stopped')) NOT VALID;

-- Foghorn delivers media_selection_failed when a restream finds no tracks its
-- destination accepts. Without it here every delivery of that status fails.
ALTER TABLE commodore.push_targets
    DROP CONSTRAINT IF EXISTS ck_commodore_push_targets_reason_code;
ALTER TABLE commodore.push_targets
    ADD CONSTRAINT ck_commodore_push_targets_reason_code
    CHECK (reason_code IN (
        'unspecified', 'connected', 'completed', 'destination_rejected',
        'network_error', 'process_error', 'capacity_exhausted',
        'configuration_error', 'edge_upgrade_required', 'media_selection_failed',
        'stopped'
    )) NOT VALID;

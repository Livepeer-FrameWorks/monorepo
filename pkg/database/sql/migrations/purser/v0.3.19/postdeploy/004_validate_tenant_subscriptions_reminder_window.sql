DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('purser.idx_tenant_subscriptions_reminder_window') AND indisvalid AND indisready
    ) THEN
        RAISE EXCEPTION 'purser index idx_tenant_subscriptions_reminder_window is missing or not ready';
    END IF;
END $$;

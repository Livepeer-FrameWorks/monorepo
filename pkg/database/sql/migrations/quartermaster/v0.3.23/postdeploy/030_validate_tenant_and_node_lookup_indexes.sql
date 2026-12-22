DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('quartermaster.idx_qm_bootstrap_tokens_tenant') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'quartermaster.idx_qm_bootstrap_tokens_tenant is missing or invalid'; END IF;
END $$;
DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('quartermaster.idx_qm_bootstrap_tokens_cluster') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'quartermaster.idx_qm_bootstrap_tokens_cluster is missing or invalid'; END IF;
END $$;
DO $$ BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index WHERE indexrelid = to_regclass('quartermaster.idx_qm_service_instances_node_id') AND indisvalid AND indisready
    ) THEN RAISE EXCEPTION 'quartermaster.idx_qm_service_instances_node_id is missing or invalid'; END IF;
END $$;

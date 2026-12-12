DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_index state
        WHERE state.indexrelid = to_regclass('purser.uq_op_credit_adjustment_reverses')
          AND state.indrelid = 'purser.operator_credit_ledger'::regclass
          AND state.indisunique AND state.indisvalid AND state.indisready
          AND pg_get_indexdef(state.indexrelid) !~ ' HASH([, )])'
    ) THEN
        RAISE EXCEPTION 'uq_op_credit_adjustment_reverses is absent, invalid, not unique, or hash-sharded';
    END IF;
END $$;

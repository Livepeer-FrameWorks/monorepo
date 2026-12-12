-- Each operator credit clawback is cancelled by at most one adjustment, so a
-- returned reversal processed twice (a redelivered won dispute or failed
-- refund, or two workers at once) cannot cancel the same clawback again.
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_op_credit_adjustment_reverses
    ON purser.operator_credit_ledger (
        reverses_ledger_id ASC
    )
    WHERE entry_type = 'adjustment';

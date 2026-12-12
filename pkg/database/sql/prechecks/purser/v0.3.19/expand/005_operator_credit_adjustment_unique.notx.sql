-- Operator credit clawbacks cancelled by more than one adjustment, which uq_op_credit_adjustment_reverses would
-- reject. Each later adjustment returned the same clawback again, so the operator was credited twice.
-- Remediation: keep the oldest adjustment of each clawback, delete the later ones after checking that no payout
-- batch includes them, then run the release again.
SELECT a.reverses_ledger_id AS clawback_ledger_id,
       a.id AS adjustment_ledger_id,
       a.cluster_owner_tenant_id,
       a.status,
       a.payout_batch_id,
       a.created_at
  FROM purser.operator_credit_ledger a
 WHERE a.entry_type = 'adjustment'
   AND a.reverses_ledger_id IN (
         SELECT d.reverses_ledger_id
           FROM purser.operator_credit_ledger d
          WHERE d.entry_type = 'adjustment'
          GROUP BY d.reverses_ledger_id
         HAVING count(*) > 1)
 ORDER BY a.reverses_ledger_id, a.created_at, a.id

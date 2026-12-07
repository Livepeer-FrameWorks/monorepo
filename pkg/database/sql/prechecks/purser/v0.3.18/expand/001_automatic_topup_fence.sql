-- Automatic top-up attempts that a Purser without the fence could still charge: reserved, or submitted without a
-- provider payment. The fence does not stop a charge an old binary already decided on, so the release waits until
-- none is in flight.
-- Remediation: disable the tenant's top-ups (frameworks admin billing automatic-topup disable --tenant-id <tenant_id>
-- --reason "...") so a reserved attempt cancels on its next queue run; a submitted attempt has to settle or fail at the
-- provider first. Then run the release again.
SELECT a.tenant_id,
       a.id AS attempt_id,
       a.status,
       a.created_at,
       a.updated_at
  FROM purser.automatic_topup_attempts a
 WHERE a.status = 'reserved'
    OR (a.status = 'submitted' AND a.provider_payment_id IS NULL)
 ORDER BY a.created_at, a.id

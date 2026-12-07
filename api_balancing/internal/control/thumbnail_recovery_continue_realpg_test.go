//go:build schema_verify

package control

import (
	"context"
	"errors"
	"testing"
	"time"
)

// One attempt whose cleanup fails every time must not stop cleanup of the
// others: before, the pass returned at that row, and the next pass selected
// the same row first, so nothing behind it was ever collected.
func TestThumbnailRecoveryContinuesPastAFailingAttempt_RealPG(t *testing.T) {
	conn := startRealPG(t)
	ctx := context.Background()
	for _, statement := range []string{
		// 40 superseded versions plus the failing one, which is the oldest and
		// so the first selected.
		`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token,superseded_at)
   SELECT 'cont-old-'||n,'cont-tenant','cont-asset-'||n,'cont-node','cont-cluster','published','cont-old-'||n,
          4503599627370496+n,NOW()+INTERVAL '1 hour','lease-old-'||n,NOW()-INTERVAL '1 hour'+n*INTERVAL '1 millisecond'
   FROM generate_series(1,40) n
   UNION ALL
   SELECT 'cont-bad','cont-tenant','cont-asset-bad','cont-node','cont-cluster','published','cont-bad',
          4503599627370496,NOW()+INTERVAL '1 hour','lease-bad',NOW()-INTERVAL '2 hours'`,
		`INSERT INTO foghorn.thumbnail_task_assignment
   (attempt_id,tenant_id,asset_key,node_id,destination_cluster,status,version,claim_seq,expiry,publish_lease_token)
   SELECT 'cont-head-'||n,'cont-tenant','cont-asset-'||n,'cont-node','cont-cluster','published','cont-head-'||n,
          4503599627370600+n,NOW()+INTERVAL '1 hour','lease-head-'||n
   FROM generate_series(1,40) n
   UNION ALL
   SELECT 'cont-head-bad','cont-tenant','cont-asset-bad','cont-node','cont-cluster','published','cont-head-bad',
          4503599627370600,NOW()+INTERVAL '1 hour','lease-head-bad'`,
		`INSERT INTO foghorn.thumbnail_active_pointer(asset_key,tenant_id,active_version,active_token)
   SELECT 'cont-asset-'||n,'cont-tenant','cont-head-'||n,'lease-head-'||n FROM generate_series(1,40) n
   UNION ALL SELECT 'cont-asset-bad','cont-tenant','cont-head-bad','lease-head-bad'`,
		`CREATE FUNCTION foghorn.test_refuse_cont_bad() RETURNS trigger LANGUAGE plpgsql AS $$
   BEGIN RAISE EXCEPTION 'cleanup of this attempt always fails'; END $$`,
		`CREATE TRIGGER test_refuse_cont_bad BEFORE DELETE ON foghorn.thumbnail_task_assignment
   FOR EACH ROW WHEN (OLD.attempt_id = 'cont-bad') EXECUTE FUNCTION foghorn.test_refuse_cont_bad()`,
	} {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"cont-exp-1", "cont-exp-2", "cont-exp-3", "cont-exp-4", "cont-exp-5"} {
		if ok, err := ClaimThumbnailAttempt(ctx, conn, id, "cont-tenant", "cont-asset-"+id, "cont-node", "cont-cluster", []string{"poster.jpg"}, time.Now().Add(-time.Hour)); err != nil || !ok {
			t.Fatalf("claim %s: ok=%v err=%v", id, ok, err)
		}
	}

	_, failed, gced, err := RecoverStuckThumbnailAttempts(ctx, conn, time.Now(), 100)
	if gced != 40 || failed != 5 {
		t.Fatalf("one pass collected %d superseded and failed %d expired attempts (err=%v), want 40 and 5", gced, failed, err)
	}
	var rowErr *ThumbnailRecoveryError
	if !errors.As(err, &rowErr) || rowErr.AttemptID != "cont-bad" || rowErr.Phase != "superseded" {
		t.Fatalf("pass error = %v, want the failing attempt reported with its phase", err)
	}
	var backedOff bool
	if err := conn.QueryRowContext(ctx, `SELECT recovery_next_attempt_at > NOW() FROM foghorn.thumbnail_task_assignment WHERE attempt_id = 'cont-bad'`).Scan(&backedOff); err != nil || !backedOff {
		t.Fatalf("failing attempt backed off = %v (err=%v), want it left out of the next pass", backedOff, err)
	}
	if _, _, _, err := RecoverStuckThumbnailAttempts(ctx, conn, time.Now(), 100); err != nil {
		t.Fatalf("next pass = %v, want the backed-off attempt left out", err)
	}
}

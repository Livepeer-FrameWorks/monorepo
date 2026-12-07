//go:build schema_verify

package control

import (
	"context"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// TestLockTimeoutBoundsARowLockWait_RealYugabyte holds a node's report watermark row locked in one transaction and
// updates the same row from another session under lock_timeout = 500ms. A batched presence refresh can bound its wait
// for one node held by a slow write only if the update gives up with lock_not_available (55P03) close to that limit
// instead of waiting for the holder; statement_timeout is the bound otherwise.
func TestLockTimeoutBoundsARowLockWait_RealYugabyte(t *testing.T) {
	admin, _, ok := dockerpg.OpenSharedYugabyteBaselineWithDSN(t, "lock_timeout_probe", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	ctx := context.Background()
	nodeID := "lock-timeout-" + uuid.NewString()[:8]
	if _, err := admin.ExecContext(ctx, `INSERT INTO foghorn.node_artifact_report_watermark (node_id, connection_fence, seq) VALUES ($1, 1, 1)`, nodeID); err != nil {
		t.Fatal(err)
	}

	holder, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(ctx, `UPDATE foghorn.node_artifact_report_watermark SET seq = 2 WHERE node_id = $1`, nodeID); err != nil {
		t.Fatal(err)
	}

	waiter, err := admin.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = waiter.Close() }()
	if _, err := waiter.ExecContext(ctx, `SET lock_timeout = '500ms'`); err != nil {
		t.Fatal(err)
	}
	if _, err := waiter.ExecContext(ctx, `SET statement_timeout = '10s'`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, updateErr := waiter.ExecContext(ctx, `UPDATE foghorn.node_artifact_report_watermark SET seq = 3 WHERE node_id = $1`, nodeID)
	elapsed := time.Since(started)
	_, _ = waiter.ExecContext(ctx, `RESET lock_timeout`)
	_, _ = waiter.ExecContext(ctx, `RESET statement_timeout`)
	t.Logf("update of a locked row under lock_timeout=500ms returned after %s with SQLSTATE %q: %v", elapsed.Round(time.Millisecond), database.SQLState(updateErr), updateErr)

	if updateErr == nil {
		t.Fatalf("the update of a row another transaction holds succeeded after %s", elapsed.Round(time.Millisecond))
	}
	if code := database.SQLState(updateErr); code != "55P03" || elapsed > 3*time.Second {
		t.Fatalf("lock_timeout does not bound the row-lock wait: SQLSTATE %q after %s, want 55P03 within 3s", code, elapsed.Round(time.Millisecond))
	}
}

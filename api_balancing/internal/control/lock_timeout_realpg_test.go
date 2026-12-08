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

// TestRowLockWaitIsBoundedByStatementTimeout_RealYugabyte holds a node's report watermark row locked in one
// transaction and updates the same row from another session under lock_timeout = 500ms and statement_timeout = 2s.
// YugabyteDB does not apply lock_timeout to that wait: the update waits for the holder until statement_timeout
// cancels it (57014). A write that must not wait long for one node held by a slow write therefore bounds itself with
// statement_timeout; this test fails if the engine starts honouring lock_timeout here, so that choice gets revisited.
func TestRowLockWaitIsBoundedByStatementTimeout_RealYugabyte(t *testing.T) {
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
	if _, err := waiter.ExecContext(ctx, `SET statement_timeout = '2s'`); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, updateErr := waiter.ExecContext(ctx, `UPDATE foghorn.node_artifact_report_watermark SET seq = 3 WHERE node_id = $1`, nodeID)
	elapsed := time.Since(started)
	_, _ = waiter.ExecContext(ctx, `RESET lock_timeout`)
	_, _ = waiter.ExecContext(ctx, `RESET statement_timeout`)
	t.Logf("update of a locked row under lock_timeout=500ms, statement_timeout=2s returned after %s with SQLSTATE %q: %v", elapsed.Round(time.Millisecond), database.SQLState(updateErr), updateErr)

	if updateErr == nil {
		t.Fatalf("the update of a row another transaction holds succeeded after %s", elapsed.Round(time.Millisecond))
	}
	code := database.SQLState(updateErr)
	if code == "55P03" {
		t.Fatalf("lock_timeout now bounds the row-lock wait (55P03 after %s); writes that rely on statement_timeout for this can use lock_timeout", elapsed.Round(time.Millisecond))
	}
	if code != "57014" || elapsed < 1500*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("row-lock wait ended with SQLSTATE %q after %s, want statement_timeout (57014) after about 2s", code, elapsed.Round(time.Millisecond))
	}
}

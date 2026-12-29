//go:build schema_verify

package grpc

import (
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/google/uuid"
)

// A restore commit whose transaction began before another restore of the
// artifact committed still takes the later committed_at: every reader takes
// the latest restore by committed_at as the media published last, and the
// commit that takes the artifact's lock last publishes last.
func TestRestoreCommitIsLaterThanEveryCommittedRestore_RealPG(t *testing.T) {
	const size = int64(1000)
	f := newRepairFixture(t, size)
	ctx := t.Context()
	canonical := f.insertStoredVOD(t, "ordered", "vod", size, "frozen", "edge-a")
	reserve := func(sha string) string {
		t.Helper()
		attempt := uuid.NewString()
		if _, err := foghorndb.New(f.db).ReserveOperatorAssetRestore(ctx, foghorndb.ReserveOperatorAssetRestoreParams{
			TenantID: f.tenant, ArtifactHash: "ordered", Sha256: strings.Repeat(sha, 64), AttemptID: attempt,
			SourceSizeBytes: size, BackendID: f.server.localBackendID(), PreviousObjectKey: canonical + ".att-old",
			CandidateKey: canonical + ".att-" + attempt, ActorUserID: "operator", ExpiresAt: time.Now().Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		return attempt
	}
	first, second := reserve("a"), reserve("b")
	commit := func(q *foghorndb.Queries, attempt string) {
		t.Helper()
		if n, err := q.MarkOperatorRestoreCommitted(ctx, foghorndb.MarkOperatorRestoreCommittedParams{
			TenantID: f.tenant, ArtifactHash: "ordered", AttemptID: attempt, ActorUserID: "operator",
		}); err != nil || n != 1 {
			t.Fatalf("commit %s: %d rows, %v", attempt, n, err)
		}
	}

	// The first commit's transaction begins, then the second restore commits
	// on another connection before the first commit is written.
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	var began time.Time
	if err = tx.QueryRowContext(ctx, `SELECT NOW()`).Scan(&began); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	commit(foghorndb.New(f.db), second)
	commit(foghorndb.New(tx), first)
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}

	committed := map[string]time.Time{}
	rows, err := f.db.QueryContext(ctx, `SELECT attempt_id::text, committed_at FROM foghorn.operator_asset_restores
		WHERE tenant_id = $1::uuid AND artifact_hash = 'ordered'`, f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var attempt string
		var at time.Time
		if err = rows.Scan(&attempt, &at); err != nil {
			t.Fatal(err)
		}
		committed[attempt] = at
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !committed[first].After(committed[second]) {
		t.Fatalf("the commit written last has committed_at %s, not after %s of the restore committed before it (its transaction began %s)",
			committed[first].Format(time.RFC3339Nano), committed[second].Format(time.RFC3339Nano), began.Format(time.RFC3339Nano))
	}
}

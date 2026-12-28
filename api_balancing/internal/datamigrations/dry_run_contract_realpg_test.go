//go:build schema_verify

package datamigrations

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/datamigratetest"
	_ "github.com/lib/pq"
)

// Every migration the Foghorn binary registers previews inside the read-only
// transaction of `data-migrations run <id> --dry-run`, reports the seeded work,
// and leaves every Foghorn row as it was.
func TestEveryFoghornDataMigrationDryRunIsReadOnly_RealPG(t *testing.T) {
	db := datamigratetest.StartPostgres(t, "foghorn")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const tenantID = "11111111-1111-4111-8111-1111111111f1"
	for _, seed := range []struct {
		query string
		args  []any
	}{
		// foghorn_federated_artifact_lifecycle_v0_3_0: a legacy active pointer to
		// a remote origin.
		{`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_cluster_id)
VALUES ('dryrunlegacypointer000000000001', 'vod', $1, 'active', 'remote-a')`, []any{tenantID}},
		// foghorn_federated_pointer_purge_eligibility_v0_3_0: a pointer whose
		// purge clock started after its last update.
		{`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, federated_pointer, origin_cluster_id, updated_at, federated_purge_eligible_at)
VALUES ('dryrunpurgeclock00000000000001', 'vod', $1, 'ready', true, 'remote-a', NOW() - INTERVAL '1 day', NOW())`, []any{tenantID}},
		// foghorn_terminal_sync_status_v0_3_13: a deleted artifact still marked
		// as syncing.
		{`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, sync_status)
VALUES ('dryrunterminalsync000000000001', 'clip', $1, 'deleted', 'in_progress')`, []any{tenantID}},
		// foghorn_chapter_retention_from_recording_v0_3_26: a recording with a
		// retention whose chapter has none.
		{`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, retention_until)
VALUES ('dryrunchapterretentiondvr000001', 'dvr', $1, 'completed', NOW() + INTERVAL '30 days')`, []any{tenantID}},
		{`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms, state)
VALUES ('dryrunchapter', 'dryrunchapterretentiondvr000001', 'fixed_interval', 0, 60000, 'closed')`, nil},
		{`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, origin_type, origin_id, library_visible)
VALUES ('dryrunchapterretentionplay00001', 'vod', $1, 'ready', 'dvr_chapter', 'dryrunchapter', false)`, []any{tenantID}},
	} {
		if _, err := db.ExecContext(ctx, seed.query, seed.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, seed.query)
		}
	}

	// Cleanups run last-in first-out: the registry is restored first, then
	// registerOnce is left consumed exactly when the restored registry already
	// holds Foghorn's migrations.
	t.Cleanup(func() {
		registerOnce = sync.Once{}
		if datamigrate.Lookup(FederatedArtifactLifecycleID) != nil {
			registerOnce.Do(func() {})
		}
	})
	t.Cleanup(datamigrate.ReplaceRegistryForTest())
	registerOnce = sync.Once{}
	Register()

	datamigratetest.AssertEveryDryRunReadOnly(ctx, t, db, "foghorn", []string{"foghorn"}, map[string]datamigratetest.Expectation{
		FederatedArtifactLifecycleID:       datamigratetest.ExpectChanged,
		FederatedPointerPurgeEligibilityID: datamigratetest.ExpectChanged,
		TerminalSyncStatusID:               datamigratetest.ExpectChanged,
		ChapterRetentionID:                 datamigratetest.ExpectChanged,
	})
}

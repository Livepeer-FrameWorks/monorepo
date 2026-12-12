//go:build schema_verify

package dockerpg

import (
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// A test that only writes rows hands its database back for reuse. Loading a baseline costs about a minute on a
// distributed database, so an engine that changes the catalog on its own after row writes (auto-analyze) turns every
// such test into a fresh load and pushes a contract package past its go test timeout.
func TestSharedYugabyteBaselineSurvivesRowWrites(t *testing.T) {
	baseDSN := strings.TrimSpace(os.Getenv(SharedYugabyteDSNEnv))
	if baseDSN == "" {
		t.Skip("requires the shared Yugabyte fixture")
	}
	var dsn string
	if !t.Run("writer", func(t *testing.T) {
		var db *sql.DB
		db, dsn, _ = OpenSharedYugabyteBaselineWithDSN(t, "row_writes", "purser")
		if _, err := db.ExecContext(t.Context(), `INSERT INTO purser.x402_rate_limit_windows(scope, identity_hash, window_started_at, request_count)
SELECT 'test', decode(md5(g::text), 'hex'), now(), 1 FROM generate_series(1, 5000) AS g`); err != nil {
			t.Fatal(err)
		}
		// Long enough for the engine to persist the mutation counts (every 10 s) and for an auto-analyze to follow.
		time.Sleep(45 * time.Second)
	}) {
		return
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(parsed.Path, "/")
	pool := sharedBaselinePool("purser")
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, idle := range pool.idle {
		if idle.name == name {
			return
		}
	}
	t.Fatalf("database %s was not handed back for reuse after a test that only wrote rows", name)
}

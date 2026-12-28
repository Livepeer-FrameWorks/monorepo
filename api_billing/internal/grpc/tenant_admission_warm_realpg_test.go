//go:build schema_verify

package grpc

import (
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Every connection the service's pool opens, the one it keeps ready included,
// has run the admission read before a caller gets it.
func TestNewConnectionsAlreadyRanTheAdmissionRead_RealPG(t *testing.T) {
	observer, dsn := startPurserTransitionRealPGWithDSN(t)
	cfg := database.DefaultConfig()
	cfg.URL, cfg.ServiceName = dsn+"&application_name=purser-warm", "purser"
	cfg.Warm = WarmTenantAdmission
	pool, err := database.Connect(cfg, logging.NewLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := WarmTenantAdmission(t.Context(), pool); err != nil {
		t.Fatalf("the admission reads fail on the schema: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var lastQueries []string
		rows, err := observer.QueryContext(t.Context(), `SELECT query FROM pg_stat_activity WHERE application_name = 'purser-warm' AND state = 'idle'`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var query string
			if err := rows.Scan(&query); err != nil {
				t.Fatal(err)
			}
			lastQueries = append(lastQueries, query)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		warm := 0
		for _, query := range lastQueries {
			if strings.Contains(query, "tenant_verification_evidence") {
				warm++
			}
		}
		if len(lastQueries) >= 2 && warm == len(lastQueries) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d open connections ran the admission read, want all of at least 2: %q", warm, len(lastQueries), lastQueries)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

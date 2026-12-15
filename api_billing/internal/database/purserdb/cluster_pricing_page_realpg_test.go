//go:build schema_verify

package purserdb

import (
	"database/sql"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

func TestMarketplaceClusterPricingPagesWalkBothWays_RealPG(t *testing.T) {
	verifyMarketplaceClusterPricingWalk(t, startQueryCatalogRealPG(t))
}

// Purser's declared layout is colocated, and purser.cluster_pricing is one of
// its colocated tables, where the engine answers a key-order lower bound
// written as a row comparison with an empty scan.
func TestMarketplaceClusterPricingPagesWalkBothWays_RealYugabyte(t *testing.T) {
	db := startQueryCatalogRealYugabyte(t)
	requirePurserColocated(t, db)
	verifyMarketplaceClusterPricingWalk(t, db)
}

func requirePurserColocated(t *testing.T, db *sql.DB) {
	t.Helper()
	if os.Getenv(dockerpg.SharedYugabyteDSNEnv) == "" || os.Getenv(dockerpg.SharedYugabyteLayoutEnv) == "distributed" {
		return
	}
	var colocated bool
	if err := db.QueryRowContext(t.Context(), `SELECT yb_is_database_colocated()`).Scan(&colocated); err != nil {
		t.Fatal(err)
	}
	if !colocated {
		t.Fatal("the purser baseline database is not colocated; this contract covers the declared colocated layout")
	}
}

// The marketplace pages through every visible cluster newest first and back
// oldest first, with clusters sharing a created_at ordered by cluster_id, and
// skips the clusters above the tenant's tier.
func verifyMarketplaceClusterPricingWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	type cluster struct {
		id string
		at time.Time
	}
	// Pairs share a created_at, so the walk depends on the cluster_id
	// tie-break; every fifth cluster is above the tenant's tier.
	rows, err := db.QueryContext(ctx, `INSERT INTO purser.cluster_pricing (cluster_id, pricing_model, required_tier_level, created_at)
SELECT 'rowcmp-' || md5(random()::text || g::text), 'tier_inherit', CASE WHEN g % 5 = 4 THEN 3 ELSE 1 END,
       $1::timestamp + (g / 2) * INTERVAL '1 second'
FROM generate_series(0, 299) AS g
RETURNING cluster_id, created_at, required_tier_level`, base)
	if err != nil {
		t.Fatal(err)
	}
	var visible []cluster
	for rows.Next() {
		var c cluster
		var level int
		if err := rows.Scan(&c.id, &c.at, &level); err != nil {
			t.Fatal(err)
		}
		if level <= 2 {
			visible = append(visible, c)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if _, err := db.ExecContext(ctx, `ANALYZE purser.cluster_pricing`); err != nil {
		t.Fatal(err)
	}
	sort.Slice(visible, func(i, j int) bool {
		if !visible[i].at.Equal(visible[j].at) {
			return visible[i].at.Before(visible[j].at)
		}
		return visible[i].id < visible[j].id
	})
	var ascending []string
	for _, c := range visible {
		ascending = append(ascending, c.id)
	}
	descending := make([]string, len(ascending))
	for i, id := range ascending {
		descending[len(ascending)-1-i] = id
	}

	const pageSize = 50
	q := New(db)
	walk := func(backward bool, start ListMarketplaceClusterPricingPageParams) []string {
		t.Helper()
		params := start
		var got []string
		for pages := 0; ; pages++ {
			if pages > 20 {
				t.Fatal("the walk did not reach the last page")
			}
			page, err := q.ListMarketplaceClusterPricingPage(ctx, params)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range page {
				// The baseline may carry clusters of its own.
				if strings.HasPrefix(row.ClusterID, "rowcmp-") {
					got = append(got, row.ClusterID)
				}
			}
			if len(page) < pageSize {
				return got
			}
			last := page[len(page)-1]
			params = ListMarketplaceClusterPricingPageParams{
				TierLevel: 2, HasCursor: true, Backward: backward,
				CursorAt: sql.NullTime{Time: last.CreatedAt.Time, Valid: true}, CursorID: last.ClusterID,
				ResultLimit: pageSize,
			}
		}
	}
	newestFirst := walk(false, ListMarketplaceClusterPricingPageParams{TierLevel: 2, ResultLimit: pageSize})
	if strings.Join(newestFirst, ",") != strings.Join(descending, ",") {
		t.Fatalf("the newest-first walk returned %d of %d clusters, or out of order:\ngot  %v\nwant %v", len(newestFirst), len(descending), newestFirst, descending)
	}
	oldestFirst := walk(true, ListMarketplaceClusterPricingPageParams{
		TierLevel: 2, HasCursor: true, Backward: true,
		CursorAt: sql.NullTime{Time: base.Add(-time.Hour), Valid: true}, ResultLimit: pageSize,
	})
	if strings.Join(oldestFirst, ",") != strings.Join(ascending, ",") {
		t.Fatalf("the oldest-first walk returned %d of %d clusters, or out of order:\ngot  %v\nwant %v", len(oldestFirst), len(ascending), oldestFirst, ascending)
	}
}

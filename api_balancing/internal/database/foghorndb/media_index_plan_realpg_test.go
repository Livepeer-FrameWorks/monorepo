//go:build schema_verify

package foghorndb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
)

// Every seventh asset belongs to the second tenant, the others to the first.
var mediaIndexPlanTenants = []string{"7a1e0000-0000-4000-8000-000000000922", "7a1e0000-0000-4000-8000-000000000923"}

// mediaIndexPlanAsset is what the fixture stores for asset i. The SQL in
// seedMediaIndexPlanAssets derives the same values, so the expected results
// are computed from here. The combinations repeat every 2000 assets.
type mediaIndexPlanAsset struct {
	hash, cluster, format string
	stored                bool // this cell stores it, so it can be rebuilt
	outdated, unknown     bool // once outdateMediaIndexPlanAssets has run
	jobs                  int
}

func mediaIndexPlanAssetAt(i int) mediaIndexPlanAsset {
	kind := i % 100
	asset := mediaIndexPlanAsset{
		hash: fmt.Sprintf("plan-%06d", i), cluster: []string{"eu", "us"}[i/100%2], format: []string{"mkv", "mp4"}[i/200%2],
		stored: kind != 98 && kind != 99, outdated: kind >= 90 && kind < 94, unknown: kind == 94 || kind == 95, jobs: i / 400 % 5,
	}
	switch kind {
	case 96:
		asset.cluster = "ap" // No node of this cluster reports a version.
	case 97:
		asset.format = "flac" // No node reports a version of this format.
	}
	return asset
}

func (a mediaIndexPlanAsset) required() bool {
	return a.stored && a.cluster != "ap" && a.format != "flac"
}

// rebuildable reports whether its jobs let the asset be rebuilt: it has none,
// or only failures of another version.
func (a mediaIndexPlanAsset) rebuildable() bool { return a.jobs == 0 || a.jobs == 4 }

// mediaIndexPlanOwner returns an asset's tenant and the status of that tenant's
// latest index job for it. The other tenant's jobs for the asset never count.
func mediaIndexPlanOwner(t *testing.T, hash string) (tenant, jobStatus string) {
	t.Helper()
	var i int
	if _, err := fmt.Sscanf(hash, "plan-%d", &i); err != nil {
		t.Fatalf("asset %q: %v", hash, err)
	}
	tenant = mediaIndexPlanTenants[0]
	if i%7 == 0 {
		tenant = mediaIndexPlanTenants[1]
	}
	if kind, jobs := i%100, mediaIndexPlanAssetAt(i).jobs; kind >= 90 && kind <= 95 && jobs > 0 {
		jobStatus = "failed"
		if jobs == 1 {
			jobStatus = "queued"
		}
	}
	return tenant, jobStatus
}

// The background job lists at most maxActive assets every two minutes in every
// cell, so what it reads must not grow with the number of outdated assets: a
// MistServer release can make all of them outdated. The operator's counts must
// not look up the jobs of each asset either. One scan of each table takes about
// one request per 1000 rows, which is under 100 requests for this fixture. The
// operator's diagnosis may also look up the latest job of each asset it lists.
func TestMediaIndexPlansBounded_RealYugabyte(t *testing.T) {
	conn, ok := dockerpg.OpenSharedYugabyteBaseline(t, "media_index_plan", "foghorn")
	if !ok {
		t.Fatal("requires shared Yugabyte fixture")
	}
	q := New(conn)
	clusters, formats, versions := []string{"eu", "eu", "us", "us"}, []string{"mkv", "mp4", "mkv", "mp4"}, []int64{9, 5, 8, 6}
	const (
		maxActive            = 2 // jobs.mediaIndexMaxActive
		diagnosisLimit       = 100
		maxScanRequests      = 150
		maxDiagnosisRequests = maxScanRequests + 3*diagnosisLimit
	)
	listParams := func(forRebuild bool, limit int32) ListOutdatedMediaIndexesParams {
		return ListOutdatedMediaIndexesParams{
			ForRebuild: forRebuild, MinAgeSeconds: 3600, RetryAfterSeconds: 21600, MaxFailures: 3, BatchLimit: limit,
			ClusterIds: clusters, Formats: formats, Versions: versions,
		}
	}
	list := func(forRebuild bool, limit int32) []string {
		t.Helper()
		rows, err := q.ListOutdatedMediaIndexes(t.Context(), listParams(forRebuild, limit))
		if err != nil {
			t.Fatal(err)
		}
		hashes := make([]string, 0, len(rows))
		for _, row := range rows {
			hashes = append(hashes, row.ArtifactHash)
			tenant, jobStatus := mediaIndexPlanOwner(t, row.ArtifactHash)
			if row.TenantID != tenant || row.JobStatus != jobStatus {
				t.Fatalf("%s: tenant %s with latest index job %q, want %s and %q", row.ArtifactHash, row.TenantID, row.JobStatus, tenant, jobStatus)
			}
		}
		return hashes
	}
	explain := func(name string, size int, limit float64, call func(*Queries) error) {
		t.Helper()
		requests, plan := explainMediaIndexPlan(t, conn, call)
		t.Logf("MEASURED %-28s %6d assets: %s", name, size, plan)
		if requests > limit {
			t.Errorf("%s with %d assets made %.0f read requests, want at most %.0f", name, size, requests, limit)
		}
	}
	measure := func(state string, size int) {
		t.Helper()
		outdated := func(forRebuild bool, limit int32) func(*Queries) error {
			return func(q *Queries) error {
				_, err := q.ListOutdatedMediaIndexes(t.Context(), listParams(forRebuild, limit))
				return err
			}
		}
		explain(state+" rebuild", size, maxScanRequests, outdated(true, maxActive))
		explain(state+" diagnosis", size, maxDiagnosisRequests, outdated(false, diagnosisLimit))
		explain(state+" counts", size, maxScanRequests, func(q *Queries) error {
			_, err := q.CountMediaIndexes(t.Context(), CountMediaIndexesParams{ClusterIds: clusters, Formats: formats, Versions: versions})
			return err
		})
		// The stored-index verifier and its repair read one scan each per pass,
		// and the records audit one scan per report.
		explain(state+" verify", size, maxScanRequests, func(q *Queries) error {
			_, err := q.ListStoredIndexesToVerify(t.Context(), ListStoredIndexesToVerifyParams{OnlyUnverified: true, BatchLimit: 100})
			return err
		})
		explain(state+" repairs due", size, maxScanRequests, func(q *Queries) error {
			_, err := q.ListStoredIndexRepairsDue(t.Context(), ListStoredIndexRepairsDueParams{MaxAttempts: 3, BatchLimit: maxActive})
			return err
		})
		explain(state+" index problems", size, maxScanRequests, func(q *Queries) error {
			_, err := q.CountStoredIndexProblems(t.Context(), 3)
			return err
		})
		explain(state+" audit", size, maxScanRequests, func(q *Queries) error {
			_, err := q.ListStoredIndexProblems(t.Context(), ListStoredIndexProblemsParams{BatchLimit: 1000})
			return err
		})
		explain(state+" audit counts", size, maxScanRequests, func(q *Queries) error {
			_, err := q.CountUnverifiedStoredIndexes(t.Context(), "")
			return err
		})
	}

	seeded := 0
	for _, size := range []int{2000, 20000} {
		seedMediaIndexPlanAssets(t, conn, seeded+1, size)
		seeded = size
		if got := list(true, 100); len(got) != 0 {
			t.Fatalf("with every index current, %d assets are rebuilt", len(got))
		}
		measure("current", size)

		outdateMediaIndexPlanAssets(t, conn, "some")
		var outdated, rebuildable, all []string
		counts := map[string]CountMediaIndexesRow{}
		for i := 1; i <= size; i++ {
			asset := mediaIndexPlanAssetAt(i)
			if !asset.required() {
				continue
			}
			if kind := i % 100; kind < 90 || kind > 95 || asset.rebuildable() {
				all = append(all, asset.hash)
			}
			count := counts[asset.format]
			count.Format = asset.format
			switch {
			case asset.outdated:
				count.OutdatedCount++
			case asset.unknown:
				count.UnknownCount++
			default:
				count.CurrentCount++
			}
			if asset.outdated || asset.unknown {
				outdated = append(outdated, asset.hash)
				if asset.rebuildable() {
					rebuildable = append(rebuildable, asset.hash)
				}
				if asset.jobs == 1 {
					count.RebuildingCount++
				}
			}
			counts[asset.format] = count
		}
		if len(rebuildable) < 10*maxActive || len(outdated) <= len(rebuildable) {
			t.Fatalf("the fixture has %d outdated and %d rebuildable assets", len(outdated), len(rebuildable))
		}
		// Assets are stored newest first, so each list comes back in hash order.
		if got := list(true, int32(size)); !slices.Equal(got, rebuildable) {
			t.Fatalf("%d assets: %d are rebuildable, want %d", size, len(got), len(rebuildable))
		}
		if got := list(true, maxActive); !slices.Equal(got, rebuildable[:maxActive]) {
			t.Fatalf("%d assets: rebuilt %v, want %v", size, got, rebuildable[:maxActive])
		}
		if got := list(false, int32(size)); !slices.Equal(got, outdated) {
			t.Fatalf("%d assets: %d are outdated, want %d", size, len(got), len(outdated))
		}
		got, err := q.CountMediaIndexes(t.Context(), CountMediaIndexesParams{ClusterIds: clusters, Formats: formats, Versions: versions})
		if err != nil {
			t.Fatal(err)
		}
		if want := []CountMediaIndexesRow{counts["mkv"], counts["mp4"]}; !slices.Equal(got, want) {
			t.Fatalf("%d assets: counts = %+v, want %+v", size, got, want)
		}
		measure("some outdated", size)

		outdateMediaIndexPlanAssets(t, conn, "all")
		if got := list(true, int32(size)); !slices.Equal(got, all) {
			t.Fatalf("%d assets, all outdated: %d are rebuildable, want %d", size, len(got), len(all))
		}
		if got := list(true, maxActive); !slices.Equal(got, all[:maxActive]) {
			t.Fatalf("%d assets, all outdated: rebuilt %v, want %v", size, got, all[:maxActive])
		}
		measure("all outdated", size)

		// An asset is reported at once, but rebuilt only when it is an hour old.
		age := func(hash string, minutes int) {
			t.Helper()
			if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET created_at = NOW() - $2::int * INTERVAL '1 minute' WHERE artifact_hash = $1`, hash, minutes); err != nil {
				t.Fatal(err)
			}
		}
		age(all[0], 58)
		age(all[1], 62)
		if got := list(true, maxActive); !slices.Equal(got, all[1:1+maxActive]) {
			t.Fatalf("with a 58 and a 62 minute old asset, rebuilt %v, want %v", got, all[1:1+maxActive])
		}
		if got := list(false, maxActive); !slices.Equal(got, all[:maxActive]) {
			t.Fatalf("the newest outdated assets are %v, want %v", got, all[:maxActive])
		}
		if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET created_at = TIMESTAMP '2026-01-01' - right(artifact_hash, 6)::int / 2 * INTERVAL '1 second' WHERE artifact_hash IN ($1, $2)`, all[0], all[1]); err != nil {
			t.Fatal(err)
		}
		outdateMediaIndexPlanAssets(t, conn, "none")
	}
}

// seedMediaIndexPlanAssets stores assets first to last with a current index.
// Two assets share each creation time. Every asset has five finished jobs of
// other types, and the other tenant has index jobs for many of the hashes that
// would block them. The assets that can become outdated also have, by group: no index job, an
// active one, a recent failure, three old failures, or three old failures of
// another version.
func seedMediaIndexPlanAssets(t *testing.T, conn *sql.DB, first, last int) {
	t.Helper()
	const owner, other = `(CASE WHEN i % 7 = 0 THEN $2 ELSE $1 END)::uuid`, `(CASE WHEN i % 7 = 0 THEN $1 ELSE $2 END)::uuid`
	for _, statement := range []string{
		`INSERT INTO foghorn.artifacts (artifact_hash, internal_name, artifact_type, tenant_id, status, sync_status, storage_location, format, origin_cluster_id, sync_object_key, active_object_key, active_dtsh_key, dtsh_synced, dtsh_version, durable_backend_local, federated_pointer, backend_id, size_bytes, created_at)
SELECT 'plan-' || lpad(i::text, 6, '0'), 'plan-name-' || i, CASE WHEN i % 3 = 0 THEN 'clip' ELSE 'vod' END, ` + owner + `, 'ready',
       CASE WHEN i % 100 = 98 THEN 'pending' ELSE 'synced' END, 's3',
       CASE WHEN i % 100 = 97 THEN 'flac' WHEN i / 200 % 2 = 0 THEN 'mkv' ELSE 'MP4' END,
       CASE WHEN i % 100 = 96 THEN 'ap' WHEN i / 100 % 2 = 0 THEN 'eu' ELSE 'us' END,
       'k/' || i, 'k/' || i, 'i/' || i, true, 20, true, i % 100 = 99, 'backend-1', 100, TIMESTAMP '2026-01-01' - i / 2 * INTERVAL '1 second'
FROM generate_series($3::int, $4::int) i`,
		`INSERT INTO foghorn.processing_jobs (tenant_id, artifact_hash, job_type, status, created_at)
SELECT ` + owner + `, 'plan-' || lpad(i::text, 6, '0'), (ARRAY['process', 'thumbnail', 'transcode', 'audio', 'analyze'])[n], 'completed', NOW() - INTERVAL '3 days'
FROM generate_series($3::int, $4::int) i, generate_series(1, 5) n`,
		`INSERT INTO foghorn.processing_jobs (tenant_id, artifact_hash, job_type, status, source_params, created_at)
SELECT ` + other + `, 'plan-' || lpad(i::text, 6, '0'), 'index', CASE WHEN n = 1 THEN 'queued' ELSE 'failed' END,
       jsonb_build_object('index_version', v::text), NOW() - INTERVAL '1 second'
FROM generate_series($3::int, $4::int) i, unnest(ARRAY[5, 6, 8, 9]) v, generate_series(1, 4) n
WHERE i % 10 = 0 OR i % 100 BETWEEN 90 AND 95`,
		`INSERT INTO foghorn.processing_jobs (tenant_id, artifact_hash, job_type, status, source_params, created_at)
SELECT ` + owner + `, 'plan-' || lpad(i::text, 6, '0'), 'index', CASE WHEN i / 400 % 5 = 1 THEN 'queued' ELSE 'failed' END,
       jsonb_build_object('index_version', CASE WHEN i / 400 % 5 = 4 THEN '1'
           WHEN i / 100 % 2 = 0 AND i / 200 % 2 = 0 THEN '9' WHEN i / 100 % 2 = 0 THEN '5'
           WHEN i / 200 % 2 = 0 THEN '8' ELSE '6' END),
       NOW() - CASE WHEN i / 400 % 5 <= 2 THEN INTERVAL '1 minute' ELSE INTERVAL '2 days' END
FROM generate_series($3::int, $4::int) i, generate_series(1, 3) attempt
WHERE i % 100 BETWEEN 90 AND 95 AND i / 400 % 5 > 0 AND (i / 400 % 5 >= 3 OR attempt = 1)`,
	} {
		if _, err := conn.ExecContext(t.Context(), statement, mediaIndexPlanTenants[0], mediaIndexPlanTenants[1], first, last); err != nil {
			t.Fatal(err)
		}
	}
	analyzeMediaIndexPlanTables(t, conn)
}

// outdateMediaIndexPlanAssets makes the index of "none", "some" or "all" of the
// fixture's assets outdated. Some means its outdated and unknown versions.
func outdateMediaIndexPlanAssets(t *testing.T, conn *sql.DB, which string) {
	t.Helper()
	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts
SET dtsh_version = CASE WHEN $1::text = 'all' THEN 1
    WHEN $1::text = 'none' OR right(artifact_hash, 2)::int NOT BETWEEN 90 AND 95 THEN 20
    WHEN right(artifact_hash, 2)::int < 94 THEN 1 END
WHERE artifact_hash LIKE 'plan-%'`, which); err != nil {
		t.Fatal(err)
	}
	analyzeMediaIndexPlanTables(t, conn)
}

func analyzeMediaIndexPlanTables(t *testing.T, conn *sql.DB) {
	t.Helper()
	for _, table := range []string{"foghorn.artifacts", "foghorn.processing_jobs"} {
		if _, err := conn.ExecContext(t.Context(), "ANALYZE "+table); err != nil {
			t.Fatal(err)
		}
	}
}

// explainingDB explains each query it is given instead of running it.
type explainingDB struct {
	*sql.DB
	plan   []byte
	rowErr error
}

var errExplained = errors.New("explained")

func (db *explainingDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := db.explain(ctx, query, args...); err != nil {
		return nil, err
	}
	return nil, errExplained
}

// QueryRowContext also returns the query's row: a sql.Row cannot carry
// errExplained.
func (db *explainingDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	db.rowErr = db.explain(ctx, query, args...)
	return db.DB.QueryRowContext(ctx, query, args...)
}

func (db *explainingDB) explain(ctx context.Context, query string, args ...any) error {
	return db.DB.QueryRowContext(ctx, "EXPLAIN (ANALYZE, DIST, FORMAT JSON) "+query, args...).Scan(&db.plan)
}

// explainMediaIndexPlan explains the call's query twice, because the first run
// also reads the catalog. It returns the second run's read requests, and
// describes its storage work and scans.
func explainMediaIndexPlan(t *testing.T, conn *sql.DB, call func(*Queries) error) (float64, string) {
	t.Helper()
	db := &explainingDB{DB: conn}
	for range 2 {
		if err := call(New(db)); err != nil && !errors.Is(err, errExplained) {
			t.Fatal(err)
		}
		if db.rowErr != nil {
			t.Fatal(db.rowErr)
		}
	}
	raw := db.plan
	var plans []map[string]any
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatalf("read the plan: %v\n%s", err, raw)
	}
	var out []string
	for _, key := range []string{"Storage Rows Scanned", "Storage Read Requests", "Execution Time"} {
		value, ok := plans[0][key]
		if !ok {
			t.Fatalf("the plan has no %q:\n%s", key, raw)
		}
		out = append(out, fmt.Sprintf("%s %v", key, value))
	}
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if relation, ok := node["Relation Name"]; ok {
			out = append(out, fmt.Sprintf("[%v on %v %v, loops %v, rows %v]", node["Node Type"], relation, node["Index Name"], node["Actual Loops"], node["Actual Rows"]))
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if next, ok := child.(map[string]any); ok {
				walk(next)
			}
		}
	}
	if plan, ok := plans[0]["Plan"].(map[string]any); ok {
		walk(plan)
	}
	requests, ok := plans[0]["Storage Read Requests"].(float64)
	if !ok {
		t.Fatalf("read requests are %v", plans[0]["Storage Read Requests"])
	}
	return requests, strings.Join(out, "; ")
}

//go:build schema_verify

package foghorndb

import (
	"database/sql"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
)

// These contracts walk the keyset pages whose cursor is a pair of columns, on
// statistics (ANALYZE), and require every row exactly once in key order. On a
// colocated Yugabyte database a row comparison that is the scan's lower bound
// in index order returns no rows, so a cursor written that way ends the walk
// at its first page or returns nothing at all.

func TestUnattributedStoragePairsWalkEveryPair_RealPG(t *testing.T) {
	verifyUnattributedStoragePairsWalk(t, startFoghornCatalogPostgres(t))
}

func TestUnattributedStoragePairsWalkEveryPair_RealYugabyte(t *testing.T) {
	forFoghornKeysetLayouts(t, verifyUnattributedStoragePairsWalk, "foghorn.artifacts")
}

func TestSavedDVRChapterPagesWalkBothWays_RealPG(t *testing.T) {
	verifySavedDVRChapterWalk(t, startFoghornCatalogPostgres(t))
}

func TestSavedDVRChapterPagesWalkBothWays_RealYugabyte(t *testing.T) {
	forFoghornKeysetLayouts(t, verifySavedDVRChapterWalk, "foghorn.artifacts", "foghorn.dvr_chapters")
}

func TestHeldMediaAuthorityPagesWalkEveryAuthority_RealPG(t *testing.T) {
	verifyHeldMediaAuthorityWalk(t, startFoghornCatalogPostgres(t))
}

func TestHeldMediaAuthorityPagesWalkEveryAuthority_RealYugabyte(t *testing.T) {
	forFoghornKeysetLayouts(t, verifyHeldMediaAuthorityWalk, "foghorn.media_authorities")
}

// forFoghornKeysetLayouts runs verify on the foghorn baseline in its declared
// colocated layout, where these tables opt out of colocation, and in a
// colocated database where every table, these included, is colocated.
func forFoghornKeysetLayouts(t *testing.T, verify func(*testing.T, *sql.DB), tables ...string) {
	t.Run("declared layout", func(t *testing.T) {
		db := startFoghornCatalogYugabyte(t)
		if os.Getenv(dockerpg.SharedYugabyteDSNEnv) != "" && os.Getenv(dockerpg.SharedYugabyteLayoutEnv) != "distributed" {
			var colocated bool
			if err := db.QueryRowContext(t.Context(), `SELECT yb_is_database_colocated()`).Scan(&colocated); err != nil {
				t.Fatal(err)
			}
			if !colocated {
				t.Fatal("the foghorn baseline database is not colocated; these contracts cover the declared colocated layout")
			}
		}
		verify(t, db)
	})
	t.Run("every table colocated", func(t *testing.T) {
		db, ok := dockerpg.OpenSharedYugabyteColocatedBaseline(t, "foghorn", "foghorn")
		if !ok {
			t.Skip("needs the shared Yugabyte contract fixture (make target)")
		}
		for _, table := range tables {
			var colocated bool
			if err := db.QueryRowContext(t.Context(), `SELECT is_colocated FROM yb_table_properties($1::regclass)`, table).Scan(&colocated); err != nil {
				t.Fatal(err)
			}
			if !colocated {
				t.Fatalf("%s is not colocated in the every-table-colocated database", table)
			}
		}
		verify(t, db)
	})
}

// walkFoghornKeyset pages from the first page until a page shorter than size
// and returns, in page order, the keys of the rows the test inserted. next
// receives the previous page's last key, or "" for the first page.
func walkFoghornKeyset(t *testing.T, size int, ours map[string]bool, next func(after string) ([]string, error)) []string {
	t.Helper()
	after := ""
	var got []string
	for pages := 0; ; pages++ {
		if pages > 50 {
			t.Fatal("the walk did not reach its last page")
		}
		page, err := next(after)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range page {
			if ours[key] {
				got = append(got, key)
			}
		}
		if len(page) < size {
			return got
		}
		after = page[len(page)-1]
	}
}

func requireFoghornKeysetWalk(t *testing.T, name string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s returned %d of %d rows, or out of key order:\ngot  %v\nwant %v", name, len(got), len(want), got, want)
	}
}

func foghornKeySet(keys []string) map[string]bool {
	set := make(map[string]bool, len(keys))
	for _, key := range keys {
		set[key] = true
	}
	return set
}

func analyzeFoghornKeysetTables(t *testing.T, db *sql.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
		if _, err := db.ExecContext(t.Context(), `ANALYZE `+table); err != nil {
			t.Fatal(err)
		}
	}
}

func logFoghornKeysetPlan(t *testing.T, db *sql.DB, name, query string, args ...any) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `EXPLAIN (COSTS OFF) `+query, args...)
	if err != nil {
		t.Fatalf("explain %s: %v", name, err)
	}
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s plan:\n%s", name, strings.Join(plan, "\n"))
}

// The storage attribution sweep walks every (tenant, cluster) pair of synced,
// non-local, non-pointer artifacts once, from the empty cursor.
func verifyUnattributedStoragePairsWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	clusters := []string{"", "cluster-a", "cluster-b", "cluster-c"}
	var want []string
	insert := func(tenant, cluster, syncStatus string, local bool) {
		t.Helper()
		var storage any
		if cluster != "" {
			storage = cluster
		}
		hash := strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := db.ExecContext(ctx, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, sync_status, storage_cluster_id, durable_backend_local)
VALUES ($1, 'clip', $2::uuid, $3, $4, $5)`, hash, tenant, syncStatus, storage, local); err != nil {
			t.Fatal(err)
		}
	}
	for n := 0; n < 6; n++ {
		tenant := uuid.NewString()
		for _, cluster := range clusters {
			// Two artifacts per pair: the sweep returns each pair once.
			insert(tenant, cluster, "synced", false)
			insert(tenant, cluster, "synced", false)
			want = append(want, tenant+"/"+cluster)
		}
		insert(tenant, "cluster-z", "pending", false)
		insert(tenant, "cluster-y", "synced", true)
	}
	analyzeFoghornKeysetTables(t, db, "foghorn.artifacts")
	sort.Strings(want)

	const size = 5
	q := New(db)
	logFoghornKeysetPlan(t, db, "ListUnattributedStoragePairs", listUnattributedStoragePairs, "", "", size)
	got := walkFoghornKeyset(t, size, foghornKeySet(want), func(after string) ([]string, error) {
		tenant, cluster, _ := strings.Cut(after, "/")
		rows, err := q.ListUnattributedStoragePairs(ctx, ListUnattributedStoragePairsParams{LastTenant: tenant, LastCluster: cluster, PageLimit: size})
		page := make([]string, len(rows))
		for i, row := range rows {
			page[i] = row.Tenant + "/" + row.Cluster
		}
		return page, err
	})
	requireFoghornKeysetWalk(t, "ListUnattributedStoragePairs", got, want)
}

// A recording's saved chapters page in start order and back, with chapters
// sharing a start ordered by chapter_id.
func verifySavedDVRChapterWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tenant := uuid.NewString()
	type chapter struct {
		id    string
		start int64
	}
	// Each recording holds several hundred chapters, so on statistics the
	// planner walks idx_foghorn_dvr_chapters_artifact instead of sorting.
	insertRecording := func() (string, []chapter) {
		t.Helper()
		parent := strings.ReplaceAll(uuid.NewString(), "-", "")
		if _, err := db.ExecContext(ctx, `INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status)
VALUES ($1, 'dvr', $2::uuid, 'completed')`, parent, tenant); err != nil {
			t.Fatal(err)
		}
		// Pairs share a start, so the walk depends on the chapter_id tie-break.
		rows, err := db.QueryContext(ctx, `INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, start_ms, end_ms)
SELECT md5(random()::text || g::text), $1, 'fixed_interval', (g / 2) * 60000, (g / 2) * 60000 + 60000
FROM generate_series(0, 299) AS g
RETURNING chapter_id, start_ms`, parent)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var chapters []chapter
		for rows.Next() {
			var c chapter
			if err := rows.Scan(&c.id, &c.start); err != nil {
				t.Fatal(err)
			}
			chapters = append(chapters, c)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return parent, chapters
	}
	parent, chapters := insertRecording()
	insertRecording()
	analyzeFoghornKeysetTables(t, db, "foghorn.artifacts", "foghorn.dvr_chapters")
	sort.Slice(chapters, func(i, j int) bool {
		if chapters[i].start != chapters[j].start {
			return chapters[i].start < chapters[j].start
		}
		return chapters[i].id < chapters[j].id
	})
	starts := make(map[string]int64, len(chapters))
	ascending := make([]string, len(chapters))
	descending := make([]string, len(chapters))
	for i, c := range chapters {
		starts[c.id] = c.start
		ascending[i] = c.id
		descending[len(chapters)-1-i] = c.id
	}

	const size = 50
	q := New(db)
	logFoghornKeysetPlan(t, db, "ListSavedDVRChaptersForward", listSavedDVRChaptersForward, tenant, parent, int64(0), int64(0), true, int64(-1), "", size)
	forward := walkFoghornKeyset(t, size, foghornKeySet(ascending), func(after string) ([]string, error) {
		rows, err := q.ListSavedDVRChaptersForward(ctx, ListSavedDVRChaptersForwardParams{TenantID: tenant, ArtifactHash: parent, HasCursor: after != "", CursorStartMs: starts[after], CursorID: after, PageLimit: size})
		page := make([]string, len(rows))
		for i, row := range rows {
			page[i] = row.FoghornDvrChapter.ChapterID
		}
		return page, err
	})
	requireFoghornKeysetWalk(t, "ListSavedDVRChaptersForward", forward, ascending)
	backward := walkFoghornKeyset(t, size, foghornKeySet(descending), func(after string) ([]string, error) {
		rows, err := q.ListSavedDVRChaptersBackward(ctx, ListSavedDVRChaptersBackwardParams{TenantID: tenant, ArtifactHash: parent, HasCursor: after != "", CursorStartMs: starts[after], CursorID: after, PageLimit: size})
		page := make([]string, len(rows))
		for i, row := range rows {
			page[i] = row.FoghornDvrChapter.ChapterID
		}
		return page, err
	})
	requireFoghornKeysetWalk(t, "ListSavedDVRChaptersBackward", backward, descending)
}

// Recovery and collection walk every unexpired held authority in
// (kind, id) byte order from the empty cursor.
func verifyHeldMediaAuthorityWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	var want []string
	insert := func(prefix string, validUntil time.Time) {
		t.Helper()
		// Ids alternate in case, so byte order differs from a linguistic collation.
		rows, err := db.QueryContext(ctx, `INSERT INTO foghorn.media_authorities
(authority_kind, authority_id, authority_version, signer_key_id, audience_cell_id, issued_at, refresh_after, valid_until,
 payload_sha256, signed_envelope, payload)
SELECT kind, id, 1, 'signer', 'cell-a', $2::timestamptz - INTERVAL '2 hours', $2::timestamptz - INTERVAL '1 hour', $2::timestamptz,
       sha256((kind || '/' || id)::bytea), '\x01'::bytea, '\x01'::bytea
FROM unnest(ARRAY['media_object', 'tenant']) AS kind,
     generate_series(0, 149) AS g,
     LATERAL (SELECT CASE g % 2 WHEN 0 THEN upper($1::text) ELSE $1::text END || '-' || lpad(((g * 7) % 150)::text, 3, '0') AS id) AS named
RETURNING authority_kind, authority_id`, prefix, validUntil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var kind, id string
			if err := rows.Scan(&kind, &id); err != nil {
				t.Fatal(err)
			}
			if validUntil.After(now) {
				want = append(want, kind+"/"+id)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	insert("keyset", now.Add(time.Hour))
	insert("expired", now.Add(-time.Minute))
	analyzeFoghornKeysetTables(t, db, "foghorn.media_authorities")
	sort.Strings(want)

	const size = 50
	q := New(db)
	logFoghornKeysetPlan(t, db, "ListHeldMediaAuthorityPage", listHeldMediaAuthorityPage, now, "", "", size)
	got := walkFoghornKeyset(t, size, foghornKeySet(want), func(after string) ([]string, error) {
		kind, id, _ := strings.Cut(after, "/")
		rows, err := q.ListHeldMediaAuthorityPage(ctx, ListHeldMediaAuthorityPageParams{AsOf: now, AfterKind: kind, AfterID: id, PageSize: size})
		page := make([]string, len(rows))
		for i, row := range rows {
			page[i] = row.AuthorityKind + "/" + row.AuthorityID
		}
		return page, err
	})
	requireFoghornKeysetWalk(t, "ListHeldMediaAuthorityPage", got, want)
}

//go:build schema_verify

package commodoredb

import (
	"database/sql"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

// These contracts walk the keyset pages of the sweeps and listings whose
// cursor is a (time, id) or (id, time) pair, on statistics (ANALYZE), and
// require every row exactly once in key order. On a colocated Yugabyte
// database a row comparison that is the scan's lower bound in index order
// returns no rows, so a cursor written that way ends the walk at its first
// page or returns nothing at all.

func TestSessionRetentionSweepsWalkEveryKey_RealPG(t *testing.T) {
	verifySessionRetentionWalk(t, startCommodoreQueryCatalogRealPG(t))
}

func TestSessionRetentionSweepsWalkEveryKey_RealYugabyte(t *testing.T) {
	forCommodoreKeysetLayouts(t, verifySessionRetentionWalk, "commodore.auth_sessions", "commodore.refresh_tokens")
}

func TestAPITokenPagesWalkBothWays_RealPG(t *testing.T) {
	verifyAPITokenWalk(t, startCommodoreQueryCatalogRealPG(t))
}

func TestAPITokenPagesWalkBothWays_RealYugabyte(t *testing.T) {
	forCommodoreKeysetLayouts(t, verifyAPITokenWalk, "commodore.api_tokens")
}

func TestStreamPagesWalkBothWays_RealPG(t *testing.T) {
	verifyStreamWalk(t, startCommodoreQueryCatalogRealPG(t))
}

func TestStreamPagesWalkBothWays_RealYugabyte(t *testing.T) {
	forCommodoreKeysetLayouts(t, verifyStreamWalk, "commodore.streams")
}

func TestPlacementActivationBacklogWalksEveryChange_RealPG(t *testing.T) {
	verifyPlacementActivationWalk(t, startCommodoreQueryCatalogRealPG(t))
}

func TestPlacementActivationBacklogWalksEveryChange_RealYugabyte(t *testing.T) {
	forCommodoreKeysetLayouts(t, verifyPlacementActivationWalk, "commodore.media_placement_changes")
}

// forCommodoreKeysetLayouts runs verify on the commodore baseline in its
// declared colocated layout, where these tables opt out of colocation, and in
// a colocated database where every table, these included, is colocated.
func forCommodoreKeysetLayouts(t *testing.T, verify func(*testing.T, *sql.DB), tables ...string) {
	t.Run("declared layout", func(t *testing.T) {
		db := startCommodoreQueryCatalogRealYugabyte(t)
		if os.Getenv(dockerpg.SharedYugabyteDSNEnv) != "" && os.Getenv(dockerpg.SharedYugabyteLayoutEnv) != "distributed" {
			var colocated bool
			if err := db.QueryRowContext(t.Context(), `SELECT yb_is_database_colocated()`).Scan(&colocated); err != nil {
				t.Fatal(err)
			}
			if !colocated {
				t.Fatal("the commodore baseline database is not colocated; these contracts cover the declared colocated layout")
			}
		}
		verify(t, db)
	})
	t.Run("every table colocated", func(t *testing.T) {
		db, ok := dockerpg.OpenSharedYugabyteColocatedBaseline(t, "commodore", "commodore")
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

// keysetRow is one row of a keyset page: the cursor the next page continues
// after, and the key the walk records.
type keysetRow struct {
	at  time.Time
	id  string
	key string
}

// walkKeyset pages from start until a page shorter than size and returns, in
// page order, the keys of the rows the test inserted.
func walkKeyset(t *testing.T, size int, start keysetRow, ours map[string]bool, list func(after keysetRow) ([]keysetRow, error)) []string {
	t.Helper()
	after := start
	var got []string
	for pages := 0; ; pages++ {
		if pages > 50 {
			t.Fatal("the walk did not reach its last page")
		}
		page, err := list(after)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page {
			if ours[row.key] {
				got = append(got, row.key)
			}
		}
		if len(page) < size {
			return got
		}
		after = page[len(page)-1]
	}
}

// keysetOrder returns the keys of rows sorted by (at, id), reversed when
// descending.
func keysetOrder(rows []keysetRow, descending bool) []string {
	sorted := append([]keysetRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].at.Equal(sorted[j].at) {
			return sorted[i].at.Before(sorted[j].at) != descending
		}
		return (sorted[i].id < sorted[j].id) != descending
	})
	keys := make([]string, len(sorted))
	for i, row := range sorted {
		keys[i] = row.key
	}
	return keys
}

func keysetSet(rows []keysetRow) map[string]bool {
	set := make(map[string]bool, len(rows))
	for _, row := range rows {
		set[row.key] = true
	}
	return set
}

func requireKeysetWalk(t *testing.T, name string, got, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s returned %d of %d rows, or out of key order:\ngot  %v\nwant %v", name, len(got), len(want), got, want)
	}
}

func analyzeKeysetTables(t *testing.T, db *sql.DB, tables ...string) {
	t.Helper()
	for _, table := range tables {
		if _, err := db.ExecContext(t.Context(), `ANALYZE `+table); err != nil {
			t.Fatal(err)
		}
	}
}

func logKeysetPlan(t *testing.T, db *sql.DB, name, query string, args ...any) {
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

const keysetNilUUID = "00000000-0000-0000-0000-000000000000"

// keysetPageSize is the page each walk asks for. The tables hold several
// hundred rows, so on statistics the planner walks the index that matches the
// page order instead of sorting the whole table.
const keysetPageSize = 50

// insertKeysetRows runs an INSERT ... RETURNING id::text, <time> and returns
// the inserted rows keyed by id.
func insertKeysetRows(t *testing.T, db *sql.DB, query string, args ...any) []keysetRow {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []keysetRow
	for rows.Next() {
		var row keysetRow
		if err := rows.Scan(&row.id, &row.at); err != nil {
			t.Fatal(err)
		}
		row.at = row.at.UTC()
		row.key = row.id
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// The four retention sweeps start from the zero cursor, as
// sessionRetentionCursor does, and walk every ended session and refresh token
// in (ended_at, id) order. Pairs share an end time, so the id tie-break is
// walked as well.
func verifySessionRetentionWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tenant, user := uuid.NewString(), uuid.NewString()
	old := time.Now().UTC().Add(-800 * time.Hour).Truncate(time.Second)
	future := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	const due, notDue = 300, 300
	expired := insertKeysetRows(t, db, `INSERT INTO commodore.auth_sessions
(tenant_id, user_id, auth_method, client_id, idle_expires_at, absolute_expires_at)
SELECT $1::uuid, $2::uuid, 'password', 'web', $3::timestamptz + (g / 2) * INTERVAL '1 second', $3::timestamptz + (g / 2) * INTERVAL '1 second'
FROM generate_series(0, $4::int - 1) AS g
RETURNING id::text, idle_expires_at`, tenant, user, old, due)
	revoked := insertKeysetRows(t, db, `INSERT INTO commodore.auth_sessions
(tenant_id, user_id, auth_method, client_id, idle_expires_at, absolute_expires_at, revoked_at, revoke_reason)
SELECT $1::uuid, $2::uuid, 'password', 'web', $3::timestamptz, $3::timestamptz, $4::timestamptz + (g / 2) * INTERVAL '1 second', 'user'
FROM generate_series(0, $5::int - 1) AS g
RETURNING id::text, revoked_at`, tenant, user, future, old, due)
	// Live sessions are in the same indexes, past the sweeps' bounds.
	insertKeysetRows(t, db, `INSERT INTO commodore.auth_sessions
(tenant_id, user_id, auth_method, client_id, idle_expires_at, absolute_expires_at)
SELECT $1::uuid, $2::uuid, 'password', 'web', $3::timestamptz + g * INTERVAL '1 second', $3::timestamptz + g * INTERVAL '1 second'
FROM generate_series(0, $4::int - 1) AS g
RETURNING id::text, idle_expires_at`, tenant, user, future, notDue)
	session := revoked[0].id
	tokens := func(sessionID any, from time.Time, count int) []keysetRow {
		t.Helper()
		return insertKeysetRows(t, db, `INSERT INTO commodore.refresh_tokens (tenant_id, user_id, session_id, token_hash, expires_at)
SELECT $1::uuid, $2::uuid, $3::uuid, md5(random()::text || g::text), $4::timestamp + (g / 2) * INTERVAL '1 second'
FROM generate_series(0, $5::int - 1) AS g
RETURNING id::text, expires_at`, tenant, user, sessionID, from, count)
	}
	unassigned := tokens(nil, old, due)
	named := tokens(session, old, due)
	tokens(nil, future, notDue)
	tokens(session, future, notDue)
	analyzeKeysetTables(t, db, "commodore.auth_sessions", "commodore.refresh_tokens")

	start := keysetRow{id: keysetNilUUID}
	q := New(db)
	logKeysetPlan(t, db, "ListExpiredSessionRetentionKeys", listExpiredSessionRetentionKeys, start.at, start.id, keysetPageSize)
	logKeysetPlan(t, db, "ListRevokedSessionRetentionKeys", listRevokedSessionRetentionKeys, start.at, start.id, keysetPageSize)
	logKeysetPlan(t, db, "ListUnassignedRefreshRetentionKeys", listUnassignedRefreshRetentionKeys, start.at, start.id, keysetPageSize)
	logKeysetPlan(t, db, "ListNamedRefreshRetentionKeys", listNamedRefreshRetentionKeys, start.at, start.id, keysetPageSize)

	requireKeysetWalk(t, "ListExpiredSessionRetentionKeys", walkKeyset(t, keysetPageSize, start, keysetSet(expired), func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListExpiredSessionRetentionKeys(ctx, ListExpiredSessionRetentionKeysParams{AfterAt: after.at, AfterID: after.id, BatchSize: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			page[i] = keysetRow{at: row.EndedAt, id: row.ID, key: row.ID}
		}
		return page, err
	}), keysetOrder(expired, false))
	requireKeysetWalk(t, "ListRevokedSessionRetentionKeys", walkKeyset(t, keysetPageSize, start, keysetSet(revoked), func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListRevokedSessionRetentionKeys(ctx, ListRevokedSessionRetentionKeysParams{AfterAt: after.at, AfterID: after.id, BatchSize: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			page[i] = keysetRow{at: row.EndedAt, id: row.ID, key: row.ID}
		}
		return page, err
	}), keysetOrder(revoked, false))
	requireKeysetWalk(t, "ListUnassignedRefreshRetentionKeys", walkKeyset(t, keysetPageSize, start, keysetSet(unassigned), func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListUnassignedRefreshRetentionKeys(ctx, ListUnassignedRefreshRetentionKeysParams{AfterAt: after.at, AfterID: after.id, BatchSize: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			page[i] = keysetRow{at: row.EndedAt, id: row.ID, key: row.ID}
		}
		return page, err
	}), keysetOrder(unassigned, false))
	requireKeysetWalk(t, "ListNamedRefreshRetentionKeys", walkKeyset(t, keysetPageSize, start, keysetSet(named), func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListNamedRefreshRetentionKeys(ctx, ListNamedRefreshRetentionKeysParams{AfterAt: after.at, AfterID: after.id, BatchSize: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			page[i] = keysetRow{at: row.EndedAt, id: row.ID, key: row.ID}
		}
		return page, err
	}), keysetOrder(named, false))
}

// A tenant's API tokens page newest first and back oldest first, through both
// the tenant listing and the operator listing.
func verifyAPITokenWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tenant, user := uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	tokens := insertKeysetRows(t, db, `INSERT INTO commodore.api_tokens (tenant_id, user_id, token_value, token_name, created_at)
SELECT $1::uuid, $2::uuid, md5(random()::text || g::text), 'keyset', $3::timestamp + (g / 2) * INTERVAL '1 second'
FROM generate_series(0, 299) AS g
RETURNING id::text, created_at`, tenant, user, base)
	insertKeysetRows(t, db, `INSERT INTO commodore.api_tokens (tenant_id, user_id, token_value, token_name, created_at)
SELECT gen_random_uuid(), $1::uuid, md5(random()::text || g::text), 'other tenant', $2::timestamp + g * INTERVAL '1 second'
FROM generate_series(0, 299) AS g
RETURNING id::text, created_at`, user, base)
	analyzeKeysetTables(t, db, "commodore.api_tokens")

	ours := keysetSet(tokens)
	before := keysetRow{at: base.Add(-time.Hour), id: keysetNilUUID}
	q := New(db)
	logKeysetPlan(t, db, "ListAPITokensBackwardBefore", listAPITokensBackwardBefore, user, true, tenant, before.at, before.id, keysetPageSize)

	first := true
	newestFirst := walkKeyset(t, keysetPageSize, keysetRow{}, ours, func(after keysetRow) ([]keysetRow, error) {
		var page []keysetRow
		if first {
			first = false
			rows, err := q.ListAPITokensForward(ctx, ListAPITokensForwardParams{UserID: user, TenantManager: true, TenantID: tenant, RowLimit: keysetPageSize})
			for _, row := range rows {
				page = append(page, keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID})
			}
			return page, err
		}
		rows, err := q.ListAPITokensForwardAfter(ctx, ListAPITokensForwardAfterParams{UserID: user, TenantManager: true, TenantID: tenant, CursorTime: after.at, CursorID: after.id, RowLimit: keysetPageSize})
		for _, row := range rows {
			page = append(page, keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID})
		}
		return page, err
	})
	requireKeysetWalk(t, "ListAPITokensForwardAfter", newestFirst, keysetOrder(tokens, true))
	oldestFirst := walkKeyset(t, keysetPageSize, before, ours, func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListAPITokensBackwardBefore(ctx, ListAPITokensBackwardBeforeParams{UserID: user, TenantManager: true, TenantID: tenant, CursorTime: after.at, CursorID: after.id, RowLimit: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			page[i] = keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID}
		}
		return page, err
	})
	requireKeysetWalk(t, "ListAPITokensBackwardBefore", oldestFirst, keysetOrder(tokens, false))

	filter := AdminAPITokenFilter{TenantID: tenant, Accepted: []string{"streams:read"}}
	adminPage := func(backward bool) func(after keysetRow) ([]keysetRow, error) {
		return func(after keysetRow) ([]keysetRow, error) {
			page := AdminAPITokenPage{Backward: backward, RowLimit: keysetPageSize}
			if after.id != "" {
				at := after.at
				page.CursorTime, page.CursorID = &at, after.id
			}
			rows, err := q.ListAdminAPITokens(ctx, filter, page)
			out := make([]keysetRow, len(rows))
			for i, row := range rows {
				out[i] = keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID}
			}
			return out, err
		}
	}
	requireKeysetWalk(t, "ListAdminAPITokens forward", walkKeyset(t, keysetPageSize, keysetRow{}, ours, adminPage(false)), keysetOrder(tokens, true))
	requireKeysetWalk(t, "ListAdminAPITokens backward", walkKeyset(t, keysetPageSize, before, ours, adminPage(true)), keysetOrder(tokens, false))
}

// A user's streams page newest first and back oldest first; deleted streams
// and other users' streams stay out.
func verifyStreamWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	tenant, user := uuid.NewString(), uuid.NewString()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	insert := func(owner string, deleted bool) []keysetRow {
		t.Helper()
		return insertKeysetRows(t, db, `INSERT INTO commodore.streams
(tenant_id, user_id, stream_key, playback_id, internal_name, title, created_at, deleted_at)
SELECT $1::uuid, $2::uuid, 'key-' || $5 || '-' || g, 'play-' || $5 || '-' || g, 'live-' || $5 || '-' || g, 'Keyset',
       $3::timestamp + (g / 2) * INTERVAL '1 second', CASE WHEN $4::boolean THEN $3::timestamp END
FROM generate_series(0, 299) AS g
RETURNING id::text, created_at`, tenant, owner, base, deleted, uuid.NewString())
	}
	streams := insert(user, false)
	insert(user, true)
	insert(uuid.NewString(), false)
	analyzeKeysetTables(t, db, "commodore.streams")

	ours := keysetSet(streams)
	before := keysetRow{at: base.Add(-time.Hour), id: keysetNilUUID}
	q := New(db)
	logKeysetPlan(t, db, "ListStreamsBackwardBefore", listStreamsBackwardBefore, user, tenant, false, "", before.at, before.id, keysetPageSize)

	first := true
	newestFirst := walkKeyset(t, keysetPageSize, keysetRow{}, ours, func(after keysetRow) ([]keysetRow, error) {
		var page []keysetRow
		if first {
			first = false
			rows, err := q.ListStreamsForward(ctx, ListStreamsForwardParams{UserID: user, TenantID: tenant, RowLimit: keysetPageSize})
			for _, row := range rows {
				page = append(page, keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID})
			}
			return page, err
		}
		rows, err := q.ListStreamsForwardAfter(ctx, ListStreamsForwardAfterParams{UserID: user, TenantID: tenant, CursorTime: after.at, CursorID: after.id, RowLimit: keysetPageSize})
		for _, row := range rows {
			page = append(page, keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID})
		}
		return page, err
	})
	requireKeysetWalk(t, "ListStreamsForwardAfter", newestFirst, keysetOrder(streams, true))
	oldestFirst := walkKeyset(t, keysetPageSize, before, ours, func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListStreamsBackwardBefore(ctx, ListStreamsBackwardBeforeParams{UserID: user, TenantID: tenant, CursorTime: after.at, CursorID: after.id, RowLimit: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			page[i] = keysetRow{at: row.CreatedAt.Time, id: row.ID, key: row.ID}
		}
		return page, err
	})
	requireKeysetWalk(t, "ListStreamsBackwardBefore", oldestFirst, keysetOrder(streams, false))
}

// The activation backlog walks every unresolved placement change in
// (tenant_id, created_at) order from placementSweepStart's cursor, several
// changes per tenant.
func verifyPlacementActivationWalk(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	tenants := make([]string, 40)
	for i := range tenants {
		tenants[i] = uuid.NewString()
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO commodore.media_placement_policies (tenant_id, scope_kind, scope_id, revision, policy_payload)
SELECT tenant_id, 'tenant', tenant_id, 10, '\x01'::bytea FROM unnest($1::uuid[]) AS tenant_id`, pq.Array(tenants)); err != nil {
		t.Fatal(err)
	}
	// Revisions 3 and 10 of each tenant are blocked and effective; only the
	// effective ones stay out of the backlog.
	rows, err := db.QueryContext(ctx, `INSERT INTO commodore.media_placement_changes
  (tenant_id, scope_kind, scope_id, idempotency_key, request_sha256, revision, parent_revision,
   policy_digest, review_digest, previous_policy_payload, policy_payload, actor_id, rollout_status, created_at, updated_at)
SELECT k.tenant_id, 'tenant', k.tenant_id, 'keyset-' || r, sha256(('keyset-' || r)::bytea), r, 0,
       repeat('b', 64), repeat('c', 64), '\x'::bytea, '\x01'::bytea, 'operator',
       CASE r WHEN 3 THEN 'blocked' WHEN 10 THEN 'effective' ELSE 'pending' END,
       $1::timestamptz + r * INTERVAL '1 minute', $1::timestamptz + r * INTERVAL '1 minute'
FROM unnest($2::uuid[]) AS k(tenant_id), generate_series(1, 10) AS r
RETURNING tenant_id::text, created_at, rollout_status`, base, pq.Array(tenants))
	if err != nil {
		t.Fatal(err)
	}
	var changes []keysetRow
	for rows.Next() {
		var tenant, status string
		var at time.Time
		if err := rows.Scan(&tenant, &at, &status); err != nil {
			t.Fatal(err)
		}
		if status != "effective" {
			at = at.UTC()
			changes = append(changes, keysetRow{at: at, id: tenant, key: tenant + "/" + at.Format(time.RFC3339)})
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	analyzeKeysetTables(t, db, "commodore.media_placement_changes")
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].id != changes[j].id {
			return changes[i].id < changes[j].id
		}
		return changes[i].at.Before(changes[j].at)
	})
	want := make([]string, len(changes))
	for i, change := range changes {
		want[i] = change.key
	}

	start := keysetRow{at: time.Unix(0, 0).UTC(), id: keysetNilUUID}
	q := New(db)
	logKeysetPlan(t, db, "ListAuthoritiesAwaitingActivation", listAuthoritiesAwaitingActivation, int64(1000), start.id, start.at, keysetPageSize)
	got := walkKeyset(t, keysetPageSize, start, keysetSet(changes), func(after keysetRow) ([]keysetRow, error) {
		rows, err := q.ListAuthoritiesAwaitingActivation(ctx, ListAuthoritiesAwaitingActivationParams{MinAgeMs: 1000, AfterTenantID: after.id, AfterCreatedAt: after.at, MaxRows: keysetPageSize})
		page := make([]keysetRow, len(rows))
		for i, row := range rows {
			at := row.CreatedAt.UTC()
			page[i] = keysetRow{at: at, id: row.TenantID, key: row.TenantID + "/" + at.Format(time.RFC3339)}
		}
		return page, err
	})
	requireKeysetWalk(t, "ListAuthoritiesAwaitingActivation", got, want)
}

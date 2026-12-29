//go:build schema_verify

package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
)

// A stored index the verifier finds not to describe its media is retired and
// rebuilt from the stored media like a forced reindex, bound to that media,
// a few at a time, with a backoff, and at most StoredIndexMaxRepairs times.
// An index that stays bad is left in place and counted as unrepairable. Only
// indexes not yet read against their index, media and duration are read, and
// a changed media is read again.
func TestStoredIndexRepair_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx, q := context.Background(), foghorndb.New(conn)
	const tenant = "7a1e0000-0000-4000-8000-000000000931"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := conn.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("%v\n%s", err, query)
		}
	}
	asset := func(hash string) {
		t.Helper()
		exec(`INSERT INTO foghorn.artifacts (artifact_hash, internal_name, artifact_type, tenant_id, status, sync_status, storage_location, format, origin_cluster_id,
				sync_object_key, active_object_key, active_dtsh_key, dtsh_synced, dtsh_version, dtsh_media_key, durable_backend_local, backend_id, size_bytes, duration_ms)
			VALUES ($1::text, $1::text || '-name', 'vod', $2::uuid, 'ready', 'synced', 's3', 'mkv', 'eu', 'k/' || $1::text, 'k/' || $1::text || '.att-1',
				'i/' || $1::text || '.att-1', true, 9, 'k/' || $1::text || '.att-1', true, 'backend-1', 100, 46800)`, hash, tenant)
	}
	for _, hash := range []string{"bad-a", "bad-b", "bad-c", "good", "other-media"} {
		asset(hash)
	}
	// An index stored for the previous media is bound to it.
	exec(`UPDATE foghorn.artifacts SET active_object_key = 'k/other-media.att-2' WHERE artifact_hash = 'other-media'`)

	toVerify := func() []foghorndb.ListStoredIndexesToVerifyRow {
		t.Helper()
		rows, err := q.ListStoredIndexesToVerify(ctx, foghorndb.ListStoredIndexesToVerifyParams{AfterHash: "", OnlyUnverified: true, BatchLimit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	unverified := toVerify()
	if len(unverified) != 5 {
		t.Fatalf("unverified = %d, want every stored index", len(unverified))
	}
	stamps := map[string]foghorndb.ListStoredIndexesToVerifyRow{}
	for _, row := range unverified {
		stamps[row.ArtifactHash] = row
	}
	if row := stamps["other-media"]; row.IndexMediaKey != "k/other-media.att-1" || row.MediaKey != "k/other-media.att-2" {
		t.Fatalf("the verifier cannot tell the index's media from the asset's: %+v", row)
	}
	record := func(hash, kind string) {
		t.Helper()
		row := stamps[hash]
		problem := ""
		if kind != "" {
			problem = "stored index tracks end at 12778 ms, the media lasts 46800 ms"
		}
		n, err := q.RecordStoredIndexVerification(ctx, foghorndb.RecordStoredIndexVerificationParams{
			VerifiedFor: row.VerifiedFor, ProblemKind: kind, Problem: problem, ArtifactHash: hash, TenantID: tenant, IndexKey: row.ActiveDtshKey.String,
		})
		if err != nil || n != 1 {
			t.Fatalf("record %s: %d, %v", hash, n, err)
		}
	}
	record("bad-a", "duration")
	record("bad-b", "duration")
	record("bad-c", "unreadable")
	record("good", "")
	record("other-media", "identity")
	if left := toVerify(); len(left) != 0 {
		t.Fatalf("indexes read against their current media are read again: %d", len(left))
	}

	required := MediaIndexRequirements{ClusterIDs: []string{"eu"}, Formats: []string{"mkv"}, Versions: []int64{9}}
	job := &MediaIndexRebuildJob{db: conn, logger: logging.NewLogger()}
	job.repairStoredIndexes(ctx, required)

	type indexState struct {
		synced   bool
		attempts int32
		problem  sql.NullString
	}
	state := func(hash string) indexState {
		t.Helper()
		var s indexState
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(dtsh_synced, false), dtsh_repair_attempts, dtsh_problem_kind FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).
			Scan(&s.synced, &s.attempts, &s.problem); err != nil {
			t.Fatal(err)
		}
		return s
	}
	queued := func() map[string]map[string]string {
		t.Helper()
		rows, err := conn.QueryContext(ctx, `SELECT artifact_hash, source_params FROM foghorn.processing_jobs WHERE job_type = 'index' AND status = 'queued'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[string]map[string]string{}
		for rows.Next() {
			var hash string
			var raw []byte
			if err := rows.Scan(&hash, &raw); err != nil {
				t.Fatal(err)
			}
			params := map[string]string{}
			if err := json.Unmarshal(raw, &params); err != nil {
				t.Fatal(err)
			}
			out[hash] = params
		}
		return out
	}
	jobs := queued()
	if len(jobs) != storedIndexRepairsPerPass {
		t.Fatalf("queued %d rebuilds in one pass, want %d: %v", len(jobs), storedIndexRepairsPerPass, jobs)
	}
	for hash, params := range jobs {
		if params[mist.IndexJobForceParam] != "true" || params[mist.IndexJobMediaKeyParam] != "k/"+hash+".att-1" || params[mist.IndexJobMediaSizeParam] != "100" {
			t.Fatalf("rebuild of %s = %v, want a forced rebuild bound to its stored media", hash, params)
		}
		if s := state(hash); s.synced || s.attempts != 1 {
			t.Fatalf("%s after its rebuild was queued: %+v, want retired with one attempt", hash, s)
		}
	}
	if s := state("good"); !s.synced || s.attempts != 0 || s.problem.Valid {
		t.Fatalf("a good index was touched: %+v", s)
	}

	// Nothing more while two index jobs are active.
	job.repairStoredIndexes(ctx, required)
	if n := len(queued()); n != storedIndexRepairsPerPass {
		t.Fatalf("queued %d rebuilds past the active index job limit", n)
	}

	// The rebuilt index of bad-a is bad again: each further rebuild waits for
	// its backoff, and after StoredIndexMaxRepairs the index is left alone.
	exec(`DELETE FROM foghorn.processing_jobs`)
	exec(`UPDATE foghorn.artifacts SET dtsh_repair_attempts = 0, dtsh_repair_after = NULL, dtsh_synced = true WHERE artifact_hash <> 'bad-a' AND dtsh_problem_kind IS NOT NULL`)
	exec(`UPDATE foghorn.artifacts SET dtsh_problem_kind = NULL, dtsh_problem = NULL WHERE artifact_hash IN ('bad-b', 'bad-c', 'other-media')`)
	for attempt := int32(1); attempt < StoredIndexMaxRepairs; attempt++ {
		exec(`UPDATE foghorn.artifacts SET dtsh_synced = true, active_dtsh_key = $1 WHERE artifact_hash = 'bad-a'`, fmt.Sprintf("i/bad-a.rebuilt-%d", attempt))
		row := toVerify()
		if len(row) != 1 || row[0].ArtifactHash != "bad-a" {
			t.Fatalf("the rebuilt index is not read again: %v", row)
		}
		stamps["bad-a"] = row[0]
		record("bad-a", "duration")
		job.repairStoredIndexes(ctx, required)
		if n := len(queued()); n != 0 {
			t.Fatalf("rebuild %d queued before its backoff passed", attempt+1)
		}
		exec(`UPDATE foghorn.artifacts SET dtsh_repair_after = NOW() - INTERVAL '1 second' WHERE artifact_hash = 'bad-a'`)
		job.repairStoredIndexes(ctx, required)
		if jobs := queued(); len(jobs) != 1 || jobs["bad-a"] == nil {
			t.Fatalf("rebuild %d after its backoff: %v", attempt+1, jobs)
		}
		exec(`DELETE FROM foghorn.processing_jobs`)
	}
	if s := state("bad-a"); s.attempts != StoredIndexMaxRepairs {
		t.Fatalf("bad-a after every rebuild: %+v", s)
	}
	exec(`UPDATE foghorn.artifacts SET dtsh_synced = true, active_dtsh_key = 'i/bad-a.rebuilt-last', dtsh_repair_after = NULL WHERE artifact_hash = 'bad-a'`)
	stamps["bad-a"] = toVerify()[0]
	record("bad-a", "duration")
	job.repairStoredIndexes(ctx, required)
	if n := len(queued()); n != 0 {
		t.Fatal("an index that stays bad is rebuilt past the attempt limit")
	}
	counts, err := q.CountStoredIndexProblems(ctx, StoredIndexMaxRepairs)
	if err != nil || counts.Repairable != 0 || counts.Unrepairable != 1 {
		t.Fatalf("problem counts = %+v, %v; want bad-a unrepairable", counts, err)
	}
	if s := state("bad-a"); !s.synced || s.problem.String != "duration" {
		t.Fatalf("an unrepairable index was not left in place and reported: %+v", s)
	}

	// The audit lists the unrepairable index and an index bound to other media.
	exec(`UPDATE foghorn.artifacts SET dtsh_verified_for = NULL WHERE artifact_hash = 'other-media'`)
	problems, err := q.ListStoredIndexProblems(ctx, foghorndb.ListStoredIndexProblemsParams{TenantID: tenant, BatchLimit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, p := range problems {
		listed = append(listed, p.ArtifactHash+"/"+p.ProblemKind)
	}
	if !slices.Equal(listed, []string{"bad-a/duration", "other-media/identity"}) {
		t.Fatalf("audit lists %v", listed)
	}
	unread, err := q.CountUnverifiedStoredIndexes(ctx, tenant)
	if err != nil || unread.Unverified != 1 || unread.Unbound != 0 {
		t.Fatalf("unverified = %+v, %v", unread, err)
	}

	// A good index is read again once its media changes, and the next read of
	// a fixed index clears its problem and attempts.
	exec(`UPDATE foghorn.artifacts SET active_object_key = 'k/good.att-2' WHERE artifact_hash = 'good'`)
	if rows := toVerify(); len(rows) != 2 {
		t.Fatalf("a replaced media's index is not read again: %v", rows)
	}
	exec(`UPDATE foghorn.artifacts SET active_dtsh_key = 'i/bad-a.fixed' WHERE artifact_hash = 'bad-a'`)
	for _, row := range toVerify() {
		if row.ArtifactHash == "bad-a" {
			stamps["bad-a"] = row
		}
	}
	record("bad-a", "")
	if s := state("bad-a"); s.attempts != 0 || s.problem.Valid {
		t.Fatalf("a fixed index keeps its problem: %+v", s)
	}
}

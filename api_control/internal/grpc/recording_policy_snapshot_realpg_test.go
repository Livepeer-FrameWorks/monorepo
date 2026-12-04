//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"

	"frameworks/api_control/internal/database/commodoredb"
	"frameworks/api_control/internal/datamigrations"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/sirupsen/logrus"
)

// TestRecordingPolicySnapshot_RealPG covers what a stream or recording policy
// change writes. These are plain statements without concurrency, so PostgreSQL
// is the engine; the concurrent cases run on both engines in
// recording_policy_race_realpg_test.go.
func TestRecordingPolicySnapshot_RealPG(t *testing.T) {
	db := startCommodoreRealPG(t)
	t.Run("stream change keeps ended recordings", func(t *testing.T) { testStreamChangeKeepsEndedRecordings(t, db) })
	t.Run("apply to existing media", func(t *testing.T) { testStreamChangeAppliedToExisting(t, db) })
	t.Run("recording change", func(t *testing.T) { testRecordingChange(t, db) })
	t.Run("chapter backfill keeps a chapter closed after its recording is deleted", func(t *testing.T) {
		testChapterBackfillAfterRecordingDeleted(t, db)
	})
	t.Run("converged clip copies the stream", func(t *testing.T) { testConvergedClipCopiesStream(t, db) })
	t.Run("converged clip without a stream stays pending", func(t *testing.T) { testConvergedClipWithoutStream(t, db) })
}

type streamWorldRow struct {
	table, hash, label string
	normal, applied    policyState
}

// streamWorld seeds a stream with every recording state, its chapters, clips
// and an upload, plus rows of another stream and another tenant, and records
// what an ordinary change and an apply_to_existing change must leave on each.
type streamWorld struct {
	fixture  *policyFixture
	streamID string
	rows     []streamWorldRow
	// Rows an apply_to_existing change writes.
	recordings, chapters, clips  int64
	endedRecording, endedChapter string
}

func seedStreamWorld(t *testing.T, db *sql.DB) *streamWorld {
	t.Helper()
	f := newPolicyFixture(t, db)
	w := &streamWorld{fixture: f, streamID: f.stream(f.tenantID, "s")}
	add := func(table, hash, label string, normal, applied policyState) {
		w.rows = append(w.rows, streamWorldRow{table, hash, label, normal, applied})
	}
	status := validString
	for _, r := range []struct {
		suffix  string
		seed    recordingSeed
		capture bool // takes the change without apply_to_existing
	}{
		{"r-null", recordingSeed{ready: true}, true},
		{"r-requested", recordingSeed{status: status("requested"), ready: true}, true},
		{"r-starting", recordingSeed{status: status("starting"), ready: true}, true},
		{"r-recording", recordingSeed{status: status("recording"), ready: true}, true},
		{"r-stopping", recordingSeed{status: status("stopping"), ready: true}, true},
		{"r-stopping-ended", recordingSeed{status: status("stopping"), ended: true, ready: true}, false},
		{"r-finalizing", recordingSeed{status: status("finalizing"), ready: true}, false},
		{"r-completed", recordingSeed{status: status("completed"), ended: true, ready: true}, false},
		{"r-partial", recordingSeed{status: status("completed_partial"), ready: true}, false},
		{"r-failed", recordingSeed{status: status("failed"), ended: true, ready: true}, false},
		// No policy copy yet: follows the stream whatever its state.
		{"r-unready", recordingSeed{status: status("completed"), ended: true}, true},
	} {
		hash := f.recording(f.tenantID, w.streamID, r.suffix, r.seed)
		chapter := f.chapter(f.tenantID, w.streamID, hash, r.suffix+"-c", "", false)
		normal := policyA
		if r.capture {
			normal = policyB
		}
		add("dvr_recordings", hash, r.suffix, normal, policyB)
		add("vod_assets", chapter, r.suffix+" chapter", normal, policyB)
		w.recordings++
		w.chapters++
		if r.suffix == "r-completed" {
			w.endedRecording, w.endedChapter = hash, chapter
		}
	}
	// Deleted recordings are never written, nor are their chapters.
	for _, r := range []struct {
		suffix string
		seed   recordingSeed
	}{
		{"r-deleted", recordingSeed{status: status("deleted"), ready: true}},
		{"r-tombstoned", recordingSeed{status: status("recording"), ready: true, deleted: "tombstone"}},
	} {
		hash := f.recording(f.tenantID, w.streamID, r.suffix, r.seed)
		chapter := f.chapter(f.tenantID, w.streamID, hash, r.suffix+"-c", "", false)
		add("dvr_recordings", hash, r.suffix, policyA, policyA)
		add("vod_assets", chapter, r.suffix+" chapter", policyA, policyA)
	}
	capturing := f.recording(f.tenantID, w.streamID, "r-live", recordingSeed{status: status("recording"), ready: true})
	add("dvr_recordings", capturing, "r-live", policyB, policyB)
	w.recordings++
	live := f.chapter(f.tenantID, w.streamID, capturing, "r-live-c", "", false)
	add("vod_assets", live, "r-live chapter", policyB, policyB)
	w.chapters++
	// Deleted chapters of a capturing recording are untouched.
	add("vod_assets", f.chapter(f.tenantID, w.streamID, capturing, "c-tombstoned", "", true), "tombstoned chapter", policyA, policyA)
	add("vod_assets", f.chapter(f.tenantID, w.streamID, capturing, "c-deleted", "deleted", false), "deleted chapter", policyA, policyA)
	// A chapter never linked follows the stream; one whose recording row is gone fails closed.
	add("vod_assets", f.chapter(f.tenantID, w.streamID, "", "c-unlinked", "", false), "unlinked chapter", policyB, policyB)
	w.chapters++
	add("vod_assets", f.chapter(f.tenantID, w.streamID, f.name("gone"), "c-orphan", "", false), "orphaned chapter", policyClosed, policyClosed)
	add("vod_assets", f.chapter(f.tenantID, w.streamID, "", "c-unlinked-tomb", "", true), "tombstoned unlinked chapter", policyA, policyA)
	// Clips change only with apply_to_existing; deleted clips never.
	add("clips", f.clip(f.tenantID, w.streamID, "k-live", "", false), "clip", policyA, policyB)
	add("clips", f.clip(f.tenantID, w.streamID, "k-ready", "ready", false), "ready clip", policyA, policyB)
	w.clips = 2
	add("clips", f.clip(f.tenantID, w.streamID, "k-deleted", "deleted", false), "deleted clip", policyA, policyA)
	add("clips", f.clip(f.tenantID, w.streamID, "k-tombstoned", "", true), "tombstoned clip", policyA, policyA)
	// Uploads never change.
	add("vod_assets", f.upload(f.tenantID, w.streamID, "u-upload"), "upload", policyA, policyA)
	// Another stream of the tenant, and another tenant's rows naming this stream.
	other := f.stream(f.tenantID, "s2")
	otherRecording := f.recording(f.tenantID, other, "o-recording", recordingSeed{status: status("recording"), ready: true})
	add("dvr_recordings", otherRecording, "other stream recording", policyA, policyA)
	add("vod_assets", f.chapter(f.tenantID, other, otherRecording, "o-chapter", "", false), "other stream chapter", policyA, policyA)
	add("vod_assets", f.chapter(f.tenantID, other, "", "o-unlinked", "", false), "other stream unlinked chapter", policyA, policyA)
	add("clips", f.clip(f.tenantID, other, "o-clip", "", false), "other stream clip", policyA, policyA)
	tenant2 := newPolicyFixture(t, db)
	foreignStream := tenant2.stream(tenant2.tenantID, "s")
	foreignRecording := f.recording(tenant2.tenantID, w.streamID, "t-recording", recordingSeed{status: status("recording"), ready: true})
	add("dvr_recordings", foreignRecording, "other tenant recording on this stream", policyA, policyA)
	add("vod_assets", f.chapter(tenant2.tenantID, w.streamID, foreignRecording, "t-chapter", "", false), "other tenant chapter", policyA, policyA)
	add("vod_assets", f.chapter(tenant2.tenantID, w.streamID, "", "t-unlinked", "", false), "other tenant unlinked chapter on this stream", policyA, policyA)
	add("clips", f.clip(tenant2.tenantID, w.streamID, "t-clip", "", false), "other tenant clip on this stream", policyA, policyA)
	add("clips", f.clip(tenant2.tenantID, foreignStream, "t-clip2", "", false), "other tenant clip", policyA, policyA)
	return w
}

func (w *streamWorld) check(t *testing.T, db *sql.DB, applied bool) {
	t.Helper()
	for _, row := range w.rows {
		want := row.normal
		if applied {
			want = row.applied
		}
		expectPolicy(t, db, row.table, row.hash, row.label, want)
	}
}

func tenantContext(tenantID, userID string) context.Context {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyUserID, userID)
	return context.WithValue(ctx, ctxkeys.KeyTenantID, tenantID)
}

// Item 1: an ordinary stream change leaves ended recordings and their chapters
// on the policy they recorded under.
func testStreamChangeKeepsEndedRecordings(t *testing.T, db *sql.DB) {
	w := seedStreamWorld(t, db)
	f := w.fixture
	ctx := tenantContext(f.tenantID, f.userID)
	server := &CommodoreServer{db: db, logger: logrus.New(), tokenHasher: testTokenHasher(t)}
	if _, err := server.SetPlaybackPolicy(ctx, &commodorepb.SetPlaybackPolicyRequest{StreamId: w.streamID, Type: "public"}); err != nil {
		t.Fatalf("set stream policy: %v", err)
	}
	expectPolicy(t, db, "streams", w.streamID, "stream", policyB)
	w.check(t, db, false)
	for label, playbackID := range map[string]string{
		"ended recording": w.endedRecording + "-pb",
		"ended chapter":   w.endedChapter + "-pb",
	} {
		resolved, err := server.ResolvePlaybackPolicy(ctx, &commodorepb.ResolvePlaybackPolicyRequest{PlaybackId: playbackID})
		if err != nil || resolved.GetType() != "jwt" {
			t.Errorf("%s ResolvePlaybackPolicy = %v, err = %v, want the recorded jwt policy", label, resolved, err)
		}
	}
}

// Item 2: apply_to_existing writes every live recording, chapter and clip of
// the stream, never uploads or deleted items, and counts rows written.
func testStreamChangeAppliedToExisting(t *testing.T, db *sql.DB) {
	w := seedStreamWorld(t, db)
	f := w.fixture
	want := playbackPolicyCounts{Recordings: w.recordings, Chapters: w.chapters, Clips: w.clips}
	for run := 1; run <= 2; run++ {
		tx, err := db.BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		id, counts, err := changeStreamPlaybackPolicy(f.ctx, tx, f.tenantID, w.streamID, valueB, true)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("run %d: %v", run, err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if id != w.streamID {
			t.Errorf("run %d returned stream %q, want %q", run, id, w.streamID)
		}
		if counts != want {
			t.Errorf("run %d counts = %+v, want %+v", run, counts, want)
		}
		w.check(t, db, true)
	}
}

// Item 3: a recording change works by ID or hash in any state but deleted, and
// its chapters follow.
func testRecordingChange(t *testing.T, db *sql.DB) {
	f := newPolicyFixture(t, db)
	streamID := f.stream(f.tenantID, "s")
	status := validString
	type changed struct{ DvrHash, ID string }
	change := func(target string) (changed, playbackPolicyCounts, error) {
		tx, err := db.BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		row, counts, err := changeRecordingPlaybackPolicy(f.ctx, tx, f.tenantID, target, valueC)
		if err != nil {
			_ = tx.Rollback()
			return changed{}, counts, err
		}
		return changed{row.DvrHash, row.ID}, counts, tx.Commit()
	}
	for i, seed := range []recordingSeed{
		{ready: true},
		{status: status("recording"), ready: true},
		{status: status("stopping"), ended: true, ready: true},
		{status: status("finalizing"), ready: true},
		{status: status("completed"), ended: true, ready: true},
		{status: status("completed_partial"), ended: true, ready: true},
		{status: status("failed"), ended: true, ready: true},
		{status: status("completed"), ended: true},
	} {
		suffix := "r" + string(rune('a'+i))
		hash := f.recording(f.tenantID, streamID, suffix, seed)
		first := f.chapter(f.tenantID, streamID, hash, suffix+"-c1", "", false)
		second := f.chapter(f.tenantID, streamID, hash, suffix+"-c2", "", false)
		tombstoned := f.chapter(f.tenantID, streamID, hash, suffix+"-c3", "", true)
		var id string
		if err := db.QueryRowContext(context.Background(), `SELECT id::text FROM commodore.dvr_recordings WHERE dvr_hash = $1`, hash).Scan(&id); err != nil {
			t.Fatal(err)
		}
		target := hash
		if i%2 == 0 {
			target = id
		}
		row, counts, err := change(target)
		if err != nil {
			t.Errorf("%s (%+v) by %q: %v", suffix, seed, target, err)
			continue
		}
		if row.DvrHash != hash || row.ID != id || counts != (playbackPolicyCounts{Recordings: 1, Chapters: 2}) {
			t.Errorf("%s: row = %+v counts = %+v", suffix, row, counts)
		}
		expectPolicy(t, db, "dvr_recordings", hash, suffix, policyC)
		expectPolicy(t, db, "vod_assets", first, suffix+" chapter", policyC)
		expectPolicy(t, db, "vod_assets", second, suffix+" chapter", policyC)
		expectPolicy(t, db, "vod_assets", tombstoned, suffix+" tombstoned chapter", policyA)
	}
	expectPolicy(t, db, "streams", streamID, "stream", policyA)
	other := newPolicyFixture(t, db)
	otherStream := other.stream(other.tenantID, "s")
	for label, hash := range map[string]string{
		"deleted":      f.recording(f.tenantID, streamID, "deleted", recordingSeed{status: status("deleted"), ended: true, ready: true}),
		"tombstoned":   f.recording(f.tenantID, streamID, "tombstoned", recordingSeed{status: status("completed"), ended: true, ready: true, deleted: "tombstone"}),
		"other tenant": other.recording(other.tenantID, otherStream, "foreign", recordingSeed{status: status("completed"), ended: true, ready: true}),
	} {
		var id string
		if err := db.QueryRowContext(context.Background(), `SELECT id::text FROM commodore.dvr_recordings WHERE dvr_hash = $1`, hash).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{hash, id} {
			if _, _, err := change(target); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("%s recording by %q: err = %v, want sql.ErrNoRows", label, target, err)
			}
		}
		expectPolicy(t, db, "dvr_recordings", hash, label, policyA)
	}
}

// Item 5: a chapter protected by its recording's copy stays protected after
// that recording row is deleted, even though the stream is open, when the
// chapter backfill reruns.
func testChapterBackfillAfterRecordingDeleted(t *testing.T, db *sql.DB) {
	f := newPolicyFixture(t, db)
	streamID := f.stream(f.tenantID, "s")
	recording := f.recording(f.tenantID, streamID, "r", recordingSeed{status: validString("completed"), ended: true, ready: true})
	chapter := f.chapter(f.tenantID, streamID, recording, "c", "", false)
	changeStream := func() {
		tx, err := db.BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = changeStreamPlaybackPolicy(f.ctx, tx, f.tenantID, streamID, valueB, false); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	changeStream()
	expectPolicy(t, db, "vod_assets", chapter, "chapter of the ended recording after the stream opened", policyA)
	f.exec(`DELETE FROM commodore.dvr_recordings WHERE dvr_hash = $1`, recording)
	changeStream()
	expectPolicy(t, db, "vod_assets", chapter, "chapter after its recording row was deleted", policyClosed)
	var scanned, changed, skipped int64
	if err := db.QueryRowContext(context.Background(), datamigrations.ChapterPlaybackAuthorityBatchSQL, 100).Scan(&scanned, &changed, &skipped); err != nil {
		t.Fatal(err)
	}
	expectPolicy(t, db, "vod_assets", chapter, "closed chapter after the chapter backfill", policyClosed)
}

func clipIntent(t *testing.T, db *sql.DB, f *policyFixture, streamID, suffix string) (creationIntentRow, clipCreationPayload) {
	t.Helper()
	hash := f.name(suffix)
	requestID := uuid.NewString()
	if _, err := upsertCreationIntent(f.ctx, db, f.tenantID, creationIntentKindClip, hash, requestID, "media-1", map[string]string{"kind": "clip"}); err != nil {
		t.Fatal(err)
	}
	// The payload carries the policy captured when the clip was requested.
	stale := `{"type":"jwt"}`
	secret := "secret-a"
	payload := clipCreationPayload{
		ClipID: uuid.NewString(), UserID: f.userID, StreamID: streamID, InternalName: hash + "-in", PlaybackID: hash + "-pb",
		Title: "clip", Description: "clip", ClipMode: "absolute", RequestedParams: "{}",
		RequiresAuth: true, PlaybackPolicy: &stale, WebhookSecretEnc: &secret,
	}
	return creationIntentRow{tenantID: f.tenantID, kind: creationIntentKindClip, artifactHash: hash, requestID: requestID, originClusterID: "media-1"}, payload
}

// A clip that converges after a stream change copies the stream's current
// policy, not the one captured in its intent.
func testConvergedClipCopiesStream(t *testing.T, db *sql.DB) {
	f := newPolicyFixture(t, db)
	streamID := f.stream(f.tenantID, "s")
	row, payload := clipIntent(t, db, f, streamID, "k")
	f.exec(`UPDATE commodore.streams SET requires_auth = false, playback_policy = '{"type":"public"}'::jsonb,
    playback_webhook_secret_enc = NULL WHERE id = $1`, streamID)
	server := &CommodoreServer{db: db, logger: logrus.New()}
	if err := server.commitCreationIntent(f.ctx, row, "", clipCatalogRowMutator(row, payload, 1000, 2000)); err != nil {
		t.Fatal(err)
	}
	expectPolicy(t, db, "clips", row.artifactHash, "converged clip", policyB)

	// The insert itself reads the stream; callers no longer pass a policy.
	tx, err := db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	direct := f.name("k-direct")
	if err = commodoredb.New(tx).InsertConvergedClip(f.ctx, commodoredb.InsertConvergedClipParams{
		ClipID: uuid.NewString(), TenantID: f.tenantID, UserID: f.userID, StreamID: streamID, ClipHash: direct,
		InternalName: direct + "-in", PlaybackID: direct + "-pb", StartTime: 1000, Duration: 2000,
		RequestedParams: "{}", OriginClusterID: validString("media-1"),
	}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expectPolicy(t, db, "clips", direct, "directly inserted clip", policyB)
}

// Item 7 (same as master): a clip intent without a stream stays pending and
// writes no clip row. The failure is the insert's data error, not the deleted
// parent path that compensates and aborts.
func testConvergedClipWithoutStream(t *testing.T, db *sql.DB) {
	f := newPolicyFixture(t, db)
	row, payload := clipIntent(t, db, f, "", "k-nostream")
	server := &CommodoreServer{db: db, logger: logrus.New()}
	err := server.commitCreationIntent(f.ctx, row, "", clipCatalogRowMutator(row, payload, 1000, 2000))
	var pqErr *pq.Error
	switch {
	case err == nil:
		t.Fatal("clip without a stream converged")
	case errors.Is(err, errParentStreamDeleted):
		t.Fatalf("clip without a stream took the deleted-parent path: %v", err)
	case !errors.As(err, &pqErr):
		t.Fatalf("error = %T %v, want a database error", err, err)
	}
	// master: not_null_violation on clips.stream_id; candidate: invalid uuid text.
	t.Logf("clip without stream: SQLSTATE %s (class %s): %s", pqErr.Code, pqErr.Code.Class(), pqErr.Message)
	if pqErr.Code != "23502" && pqErr.Code != "22P02" {
		t.Errorf("SQLSTATE = %s, want 22P02 (invalid uuid) or 23502 (not null)", pqErr.Code)
	}

	// Through the sweep path: the attempt is noted and the intent stays pending.
	lease := uuid.NewString()
	f.exec(`UPDATE commodore.artifact_creation_intents SET lease_token = $1::uuid, payload = $2::jsonb
WHERE tenant_id = $3::uuid AND kind = 'clip' AND artifact_hash = $4`, lease, mustJSON(t, payload), f.tenantID, row.artifactHash)
	row.leaseToken = lease
	row.payload = []byte(mustJSON(t, payload))
	server.convergeCommittedIntent(f.ctx, row, &sharedpb.GetArtifactCreationStatusResponse{EffectiveStartMs: 1000, EffectiveDurationMs: 2000})
	var statusValue string
	var attempts int
	var lastError sql.NullString
	if err := db.QueryRowContext(context.Background(), `SELECT status, attempts, last_error FROM commodore.artifact_creation_intents
WHERE tenant_id = $1::uuid AND kind = 'clip' AND artifact_hash = $2`, f.tenantID, row.artifactHash).Scan(&statusValue, &attempts, &lastError); err != nil {
		t.Fatal(err)
	}
	if statusValue != "pending" || attempts != 1 || !lastError.Valid {
		t.Errorf("intent = status %q attempts %d last_error %v, want pending with one noted attempt", statusValue, attempts, lastError)
	}
	t.Logf("noted attempt: %s", lastError.String)
	var clips int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM commodore.clips WHERE clip_hash = $1`, row.artifactHash).Scan(&clips); err != nil {
		t.Fatal(err)
	}
	if clips != 0 {
		t.Errorf("clip rows = %d, want none", clips)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

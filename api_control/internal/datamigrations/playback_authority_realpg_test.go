//go:build schema_verify

package datamigrations

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
)

// A recording that has its own policy copy keeps it: a stream change no longer
// rewrites ended recordings, so a ready recording that differs from its stream
// is the expected state, and a manual rerun of the v0.3.0 backfill must neither
// rewrite it nor report it as unfinished.
func TestDVRPlaybackAuthorityBackfillKeepsReadyRecordings_RealPG(t *testing.T) {
	db := startAuthCapsMigrationPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const (
		tenantID = "11000000-0000-4000-8000-0000000000d1"
		userID   = "21000000-0000-4000-8000-0000000000d1"
		streamID = "31000000-0000-4000-8000-0000000000d1"
	)
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title, requires_auth, playback_policy)
VALUES ($1, $2, $3, 'dvr-backfill-key', 'dvr-backfill-playback', 'dvr-backfill', 'Backfill', false, '{"type":"public"}'::jsonb)`,
		streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	// Ready copies that differ from the open stream, including one whose stream
	// row is gone.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id, stream_internal_name,
    requires_auth, playback_policy, playback_webhook_secret_enc, playback_authority_ready, lifecycle_status, ended_at)
VALUES ($1, $2, $3, 'dvr-backfill-ended', 'dvr-backfill-ended-in', 'dvr-backfill-ended-pb', 'dvr-backfill',
        true, '{"type":"webhook"}'::jsonb, 'secret-a', true, 'completed', NOW()),
       ($1, $2, '31000000-0000-4000-8000-0000000000d9', 'dvr-backfill-orphan', 'dvr-backfill-orphan-in', 'dvr-backfill-orphan-pb',
        'gone', false, '{"type":"public"}'::jsonb, NULL, true, 'completed', NOW())`,
		tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	if err := verifyDVRPlaybackAuthority(ctx, db); err != nil {
		t.Errorf("verify before run: %v, want ready recordings accepted", err)
	}
	progress, err := runDVRPlaybackAuthority(ctx, db, datamigrate.RunOptions{BatchSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if progress.Scanned != 0 || progress.Changed != 0 || !progress.Done {
		t.Errorf("run progress = %+v, want nothing scanned or changed", progress)
	}
	for hash, want := range map[string]struct {
		auth   bool
		typ    string
		secret sql.NullString
	}{
		"dvr-backfill-ended":  {true, "webhook", sql.NullString{String: "secret-a", Valid: true}},
		"dvr-backfill-orphan": {false, "public", sql.NullString{}},
	} {
		var auth bool
		var typ string
		var secret sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy->>'type', playback_webhook_secret_enc
FROM commodore.dvr_recordings WHERE dvr_hash = $1`, hash).Scan(&auth, &typ, &secret); err != nil {
			t.Fatal(err)
		}
		if auth != want.auth || typ != want.typ || secret != want.secret {
			t.Errorf("%s after run = %v/%s/%v, want its own copy %v/%s/%v", hash, auth, typ, secret, want.auth, want.typ, want.secret)
		}
	}
	if err := verifyDVRPlaybackAuthority(ctx, db); err != nil {
		t.Errorf("verify after run: %v", err)
	}

	// A recording without a copy is still backfilled from its stream.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id, stream_internal_name,
    requires_auth, playback_authority_ready)
VALUES ($1, $2, $3, 'dvr-backfill-unready', 'dvr-backfill-unready-in', 'dvr-backfill-unready-pb', 'dvr-backfill', true, false)`,
		tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	if err := verifyDVRPlaybackAuthority(ctx, db); err == nil {
		t.Error("verify accepted a recording without a policy copy")
	}
	progress, err = runDVRPlaybackAuthority(ctx, db, datamigrate.RunOptions{BatchSize: 100})
	if err != nil || progress.Scanned != 1 || progress.Changed != 1 {
		t.Errorf("run progress = %+v, err = %v, want the one unready recording", progress, err)
	}
	var auth, ready bool
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_authority_ready FROM commodore.dvr_recordings WHERE dvr_hash = 'dvr-backfill-unready'`).Scan(&auth, &ready); err != nil {
		t.Fatal(err)
	}
	if auth || !ready {
		t.Errorf("unready recording after run: requires_auth=%v ready=%v, want the stream's false/true", auth, ready)
	}
	if err := verifyDVRPlaybackAuthority(ctx, db); err != nil {
		t.Errorf("verify after second run: %v", err)
	}
}

// A chapter whose recording row is gone fails closed. A manual rerun of the
// chapter backfill must not open it from its stream, and its verify must accept
// the closed chapter.
func TestChapterPlaybackAuthorityBackfillKeepsOrphanedChaptersClosed_RealPG(t *testing.T) {
	db := startAuthCapsMigrationPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const (
		tenantID = "11000000-0000-4000-8000-0000000000d2"
		userID   = "21000000-0000-4000-8000-0000000000d2"
		streamID = "31000000-0000-4000-8000-0000000000d2"
	)
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title, requires_auth, playback_policy)
VALUES ($1, $2, $3, 'chapter-backfill-key', 'chapter-backfill-playback', 'chapter-backfill', 'Backfill', false, '{"type":"public"}'::jsonb)`,
		streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	// Two chapters linked to recordings that no longer exist: one already
	// failed closed, one still carrying its deleted recording's protected copy.
	for _, chapter := range []struct {
		hash, policy string
		secret       sql.NullString
	}{
		{"chapter-backfill-closed", "", sql.NullString{}},
		{"chapter-backfill-protected", `{"type":"webhook"}`, sql.NullString{String: "secret-a", Valid: true}},
	} {
		if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ($1::text || '-id', $2, $1::text || '-pb', $1::text, $1::text || '-gone')`, chapter.hash, tenantID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy, playback_webhook_secret_enc)
VALUES ($1, $2, $3, $4::text, $4::text || '-in', $4::text || '-pb', 'chapter.mkv', 'dvr_chapter', $4::text || '-id', false, true,
        NULLIF($5, '')::jsonb, $6)`, tenantID, userID, streamID, chapter.hash, chapter.policy, chapter.secret); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifyChapterPlaybackAuthority(ctx, db); err != nil {
		t.Errorf("verify before run: %v, want closed orphaned chapters accepted", err)
	}
	progress, err := runChapterPlaybackAuthority(ctx, db, datamigrate.RunOptions{BatchSize: 100})
	if err != nil {
		t.Fatal(err)
	}
	if progress.Scanned != 0 || progress.Changed != 0 {
		t.Errorf("run progress = %+v, want orphaned protected chapters left alone", progress)
	}
	for hash, wantType := range map[string]sql.NullString{
		"chapter-backfill-closed":    {},
		"chapter-backfill-protected": {String: "webhook", Valid: true},
	} {
		var auth bool
		var typ sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy->>'type' FROM commodore.vod_assets WHERE vod_hash = $1`, hash).Scan(&auth, &typ); err != nil {
			t.Fatal(err)
		}
		if !auth || typ != wantType {
			t.Errorf("%s after run: requires_auth=%v policy=%v, want true/%v", hash, auth, typ, wantType)
		}
	}
	if err := verifyChapterPlaybackAuthority(ctx, db); err != nil {
		t.Errorf("verify after run: %v", err)
	}

	// An open orphaned chapter has nothing to protect, so the backfill still
	// moves it to its stream as before.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ('chapter-backfill-open-id', $1, 'chapter-backfill-open-pb', 'chapter-backfill-open', 'chapter-backfill-open-gone')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy)
VALUES ($1, $2, $3, 'chapter-backfill-open', 'chapter-backfill-open-in', 'chapter-backfill-open-pb', 'chapter.mkv',
        'dvr_chapter', 'chapter-backfill-open-id', false, false, '{"type":"jwt"}'::jsonb)`, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	progress, err = runChapterPlaybackAuthority(ctx, db, datamigrate.RunOptions{BatchSize: 100})
	if err != nil || progress.Scanned != 1 || progress.Changed != 1 {
		t.Errorf("run progress = %+v, err = %v, want only the open orphaned chapter", progress, err)
	}
	if err := verifyChapterPlaybackAuthority(ctx, db); err != nil {
		t.Errorf("verify after second run: %v", err)
	}
}

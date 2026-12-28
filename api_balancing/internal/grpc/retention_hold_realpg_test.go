//go:build schema_verify

package grpc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// Correcting a recording's retention reaches it and its chapters whether or not
// an operator holds them, leaves the hold as it is, and is what keeps the media
// once the hold has ended.
func TestRetentionCorrectionUnderAnOperatorHold_RealPG(t *testing.T) {
	const tenant = "10000000-0000-0000-0000-000000000001"
	now := time.Now().UTC().Truncate(time.Second)
	for name, tc := range map[string]struct {
		hold any
		days int32
	}{
		"hold in force, keep forever":    {now.Add(60 * 24 * time.Hour), 0},
		"hold in force, longer choice":   {now.Add(60 * 24 * time.Hour), 90},
		"hold already ended, keep":       {now.Add(-time.Hour), 0},
		"hold already ended, ninety day": {now.Add(-time.Hour), 90},
		"never held":                     {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			db := startFoghornGRPCRealPG(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
					t.Fatalf("%v\n%s", err, query)
				}
			}
			ended := now.Add(-31 * 24 * time.Hour)
			for hash, kind := range map[string]string{"recording": "dvr", "chapter": "vod"} {
				exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, stream_internal_name, internal_name, status, ended_at, retention_until, operator_retain_until)
					VALUES ($1::text, $2, $3, 'stream', $1::text, 'completed', $4, $5, $6)`, hash, kind, tenant, ended, now.Add(-24*time.Hour), tc.hold)
			}
			exec(`UPDATE foghorn.artifacts SET origin_type = 'dvr_chapter', origin_id = 'chapter-id' WHERE artifact_hash = 'chapter'`)
			exec(`INSERT INTO foghorn.dvr_chapters (chapter_id, artifact_hash, mode, interval_seconds, start_ms, end_ms, state, playback_artifact_hash)
				VALUES ('chapter-id', 'recording', 'window_sized_chapters', 3600, 1, 2, 'reclaimed', 'chapter')`)

			s := &FoghornGRPCServer{db: db, logger: logging.NewLogger()}
			if _, err := s.OverrideArtifactRetention(t.Context(), &foghornpb.OverrideArtifactRetentionRequest{
				TenantId: tenant, DvrHash: "recording", ArtifactType: "dvr", AnchorToEndedAt: true, RetentionDays: tc.days,
			}); err != nil {
				t.Fatal(err)
			}
			for _, hash := range []string{"recording", "chapter"} {
				var until, hold sql.NullTime
				if err := db.QueryRowContext(t.Context(), `SELECT retention_until, operator_retain_until FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&until, &hold); err != nil {
					t.Fatal(err)
				}
				if until.Valid != (tc.days > 0) || (until.Valid && !until.Time.Equal(ended.Add(time.Duration(tc.days)*24*time.Hour))) {
					t.Errorf("%s expires at %v, want %d days after its end", hash, until, tc.days)
				}
				if want, held := tc.hold.(time.Time); hold.Valid != held || (held && !hold.Time.Equal(want)) {
					t.Errorf("%s is held until %v, want %v", hash, hold, tc.hold)
				}
				exec(`UPDATE foghorn.artifacts SET operator_retain_until = NOW() - INTERVAL '1 second' WHERE artifact_hash = $1`, hash)
				if _, err := foghorndb.New(db).ExpireArtifactIfStillEligible(t.Context(), foghorndb.ExpireArtifactIfStillEligibleParams{ArtifactHash: hash, RetentionDays: 30}); !errors.Is(err, sql.ErrNoRows) {
					t.Errorf("%s expired once its hold ended: %v", hash, err)
				}
			}
		})
	}
}

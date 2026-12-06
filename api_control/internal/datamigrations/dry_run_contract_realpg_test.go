//go:build schema_verify

package datamigrations

import (
	"context"
	"testing"
	"time"

	"frameworks/api_control/internal/placementpolicy"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/datamigrate"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/datamigratetest"
)

// Every migration the Commodore binary registers previews inside the read-only
// transaction of `data-migrations run <id> --dry-run`, reports the seeded work,
// and leaves every Commodore row as it was.
func TestEveryCommodoreDataMigrationDryRunIsReadOnly_RealPG(t *testing.T) {
	db := startAuthCapsMigrationPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	const (
		jwtSecret    = "legacy-jwt-key-material-32-bytes"
		tenantID     = "11000000-0000-4000-8000-0000000000e1"
		userID       = "21000000-0000-4000-8000-0000000000e1"
		streamID     = "31000000-0000-4000-8000-0000000000e1"
		pullStreamID = "31000000-0000-4000-8000-0000000000e2"
	)
	legacyCiphertext := func(purpose, plain string) string {
		t.Helper()
		legacy, err := fieldcrypt.DeriveFieldEncryptor([]byte(jwtSecret), purpose)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := legacy.Encrypt(plain)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO commodore.users (id, tenant_id, email, is_active, verified) VALUES ($1, $2, 'dry-run-contract@example.test', true, true)`, []any{userID, tenantID}},
		{`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title, requires_auth, playback_policy)
VALUES ($1, $2, $3, 'dry-run-key', 'dry-run-playback', 'dry-run', 'Dry run', false, '{"type":"public"}'::jsonb)`, []any{streamID, tenantID, userID}},
		// commodore_dvr_playback_authority_v0_3_0: a recording without a policy copy.
		{`INSERT INTO commodore.dvr_recordings (tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id, stream_internal_name,
    requires_auth, playback_authority_ready)
VALUES ($1, $2, $3, 'dry-run-dvr', 'dry-run-dvr-in', 'dry-run-dvr-pb', 'dry-run', true, false)`, []any{tenantID, userID, streamID}},
		// commodore_chapter_playback_authority_v0_3_0: a protected chapter of an open stream.
		{`INSERT INTO commodore.vod_assets (tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth)
VALUES ($1, $2, $3, 'dry-run-chapter', 'dry-run-chapter-in', 'dry-run-chapter-pb', 'chapter.mkv', 'dvr_chapter', 'dry-run-chapter-id', false, true)`, []any{tenantID, userID, streamID}},
		// commodore_field_encryption_v0_3_0: a push target under the legacy JWT-derived key.
		{`INSERT INTO commodore.push_targets (tenant_id, stream_id, platform, name, target_uri) VALUES ($1, $2, 'custom', 'Dry run', $3)`,
			[]any{tenantID, streamID, legacyCiphertext("push-target-uri", "rtmps://example.test/live/dry-run")}},
		// commodore_auth_sessions_v0_3_15: a live refresh token outside any session.
		{`INSERT INTO commodore.refresh_tokens (tenant_id, user_id, token_hash, created_at, expires_at, revoked)
VALUES ($1, $2, 'dry-run-head', NOW() - INTERVAL '1 hour', NOW() + INTERVAL '1 day', false)`, []any{tenantID, userID}},
		// commodore_pull_source_pins_to_stream_rules_v0_3_8: a pinned pull source without an own ingest rule.
		{`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title, ingest_mode)
VALUES ($1, $2, $3, 'dry-run-pull-key', 'dry-run-pull-playback', 'dry-run-pull', 'Dry run pull', 'pull')`, []any{pullStreamID, tenantID, userID}},
		{`INSERT INTO commodore.stream_pull_sources (stream_id, source_uri_enc, enabled, allowed_cluster_ids) VALUES ($1, $2, TRUE, '{edge-a}')`,
			[]any{pullStreamID, legacyCiphertext("pull-source-uri", "srt://example.test:9000")}},
	} {
		if _, err := db.ExecContext(ctx, seed.query, seed.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, seed.query)
		}
	}

	t.Cleanup(datamigrate.ReplaceRegistryForTest())
	Register(testFieldEncryptionSettings(jwtSecret))
	placementpolicy.RegisterPullSourcePinsToStreamRules()

	datamigratetest.AssertEveryDryRunReadOnly(ctx, t, db, "commodore", []string{"commodore"}, map[string]datamigratetest.Expectation{
		DVRPlaybackAuthorityID:                        datamigratetest.ExpectChanged,
		ChapterPlaybackAuthorityID:                    datamigratetest.ExpectChanged,
		FieldEncryptionID:                             datamigratetest.ExpectChanged,
		AuthSessionsID:                                datamigratetest.ExpectScanned,
		placementpolicy.PullSourcePinsToStreamRulesID: datamigratetest.ExpectChanged,
	})
}

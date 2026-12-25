//go:build schema_verify

package commodoredb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	dbsql "github.com/Livepeer-FrameWorks/monorepo/pkg/database/sql"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	_ "github.com/lib/pq"
)

func TestGeneratedQueryCatalogPrepares_RealPG(t *testing.T) {
	prepareCommodoreQueryCatalog(t, startCommodoreQueryCatalogRealPG(t))
}

func TestPushTargetOwnershipQueriesEnforceOwnerOrTenantManager_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const tenantID = "11000000-0000-0000-0000-000000000011"
	const ownerID = "22000000-0000-0000-0000-000000000011"
	const otherUserID = "22000000-0000-0000-0000-000000000012"
	const streamID = "33000000-0000-0000-0000-000000000011"
	const targetID = "44000000-0000-0000-0000-000000000011"
	const siblingTargetID = "44000000-0000-0000-0000-000000000012"
	const otherTenantID = "11000000-0000-0000-0000-000000000012"
	const otherTenantUserID = "22000000-0000-0000-0000-000000000013"
	const otherStreamID = "33000000-0000-0000-0000-000000000012"
	const otherTargetID = "44000000-0000-0000-0000-000000000013"
	const deletedStreamID = "33000000-0000-0000-0000-000000000013"
	const deletedTargetID = "44000000-0000-0000-0000-000000000014"
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, seed := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO commodore.users (id, tenant_id, email, password_hash, is_active)
VALUES ($1, $2, 'push-owner@example.test', 'x', TRUE),
       ($3, $2, 'push-member@example.test', 'x', TRUE),
       ($4, $5, 'push-other-tenant@example.test', 'x', TRUE)`,
			[]any{ownerID, tenantID, otherUserID, otherTenantUserID, otherTenantID}},
		{`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title)
VALUES ($1, $2, $3, 'push-owner-key', 'push-owner-playback', 'push-owner-stream', 'Push owner'),
       ($4, $5, $6, 'push-other-key', 'push-other-playback', 'push-other-stream', 'Other tenant'),
       ($7, $2, $3, 'push-deleted-key', 'push-deleted-playback', 'push-deleted-stream', 'Deleted owner')`,
			[]any{streamID, tenantID, ownerID, otherStreamID, otherTenantID, otherTenantUserID, deletedStreamID}},
		{`INSERT INTO commodore.push_targets (id, tenant_id, stream_id, platform, name, target_uri)
VALUES ($1, $2, $3, 'custom', 'Original', 'enc:v3:test:target'),
       ($4, $2, $3, 'custom', 'Sibling', 'enc:v3:test:sibling'),
       ($5, $6, $7, 'custom', 'Other', 'enc:v3:test:other'),
       ($8, $2, $9, 'custom', 'Deleted', 'enc:v3:test:deleted')`,
			[]any{targetID, tenantID, streamID, siblingTargetID, otherTargetID, otherTenantID, otherStreamID, deletedTargetID, deletedStreamID}},
		{`UPDATE commodore.streams SET deleted_at = NOW() WHERE id = $1`, []any{deletedStreamID}},
	} {
		if _, execErr := tx.ExecContext(ctx, seed.query, seed.args...); execErr != nil {
			_ = tx.Rollback()
			t.Fatal(execErr)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	queries := New(db)
	denied := UpdatePushTargetFieldsParams{
		ApplyName: true, Name: "Denied", ID: targetID, TenantID: tenantID,
		UserID: otherUserID, TenantManager: false,
	}
	if _, err := queries.UpdatePushTargetFields(ctx, denied); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("non-owner update error = %v, want sql.ErrNoRows", err)
	}
	deniedDelete := DeletePushTargetParams{ID: targetID, TenantID: tenantID, UserID: otherUserID, TenantManager: false}
	if _, err := queries.DeletePushTarget(ctx, deniedDelete); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("non-owner delete error = %v, want sql.ErrNoRows", err)
	}
	crossTenant := denied
	crossTenant.ID = otherTargetID
	if _, err := queries.UpdatePushTargetFields(ctx, crossTenant); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-tenant update error = %v, want sql.ErrNoRows", err)
	}
	crossTenantDelete := deniedDelete
	crossTenantDelete.ID = otherTargetID
	if _, err := queries.DeletePushTarget(ctx, crossTenantDelete); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-tenant delete error = %v, want sql.ErrNoRows", err)
	}

	ownerList, err := queries.ListPushTargets(ctx, ListPushTargetsParams{StreamID: streamID, TenantID: tenantID, UserID: ownerID})
	if err != nil || len(ownerList) != 2 {
		t.Fatalf("owner list rows=%d err=%v, want two siblings", len(ownerList), err)
	}
	deniedList, err := queries.ListPushTargets(ctx, ListPushTargetsParams{StreamID: streamID, TenantID: tenantID, UserID: otherUserID})
	if err != nil || len(deniedList) != 0 {
		t.Fatalf("non-owner list rows=%d err=%v, want none", len(deniedList), err)
	}
	managerList, err := queries.ListPushTargets(ctx, ListPushTargetsParams{StreamID: streamID, TenantID: tenantID, UserID: otherUserID, TenantManager: true})
	if err != nil || len(managerList) != 2 {
		t.Fatalf("tenant-manager list rows=%d err=%v, want two", len(managerList), err)
	}
	siblings, err := queries.ListPushTargetSiblingsForOwner(ctx, ListPushTargetSiblingsForOwnerParams{ID: targetID, TenantID: tenantID, UserID: ownerID})
	if err != nil || len(siblings) != 2 {
		t.Fatalf("owner siblings rows=%d err=%v, want two", len(siblings), err)
	}
	crossSiblings, err := queries.ListPushTargetSiblingsForOwner(ctx, ListPushTargetSiblingsForOwnerParams{ID: otherTargetID, TenantID: tenantID, UserID: ownerID, TenantManager: true})
	if err != nil || len(crossSiblings) != 0 {
		t.Fatalf("cross-tenant siblings rows=%d err=%v, want none", len(crossSiblings), err)
	}

	for name, params := range map[string]StreamExistsForPushTargetManagerParams{
		"owner":          {StreamID: streamID, TenantID: tenantID, UserID: ownerID},
		"tenant manager": {StreamID: streamID, TenantID: tenantID, UserID: otherUserID, TenantManager: true},
	} {
		exists, err := queries.StreamExistsForPushTargetManager(ctx, params)
		if err != nil || !exists {
			t.Fatalf("%s stream existence=%v err=%v, want true", name, exists, err)
		}
	}
	for name, params := range map[string]StreamExistsForPushTargetManagerParams{
		"non-owner":    {StreamID: streamID, TenantID: tenantID, UserID: otherUserID},
		"cross-tenant": {StreamID: otherStreamID, TenantID: tenantID, UserID: ownerID, TenantManager: true},
		"soft-deleted": {StreamID: deletedStreamID, TenantID: tenantID, UserID: ownerID, TenantManager: true},
	} {
		exists, err := queries.StreamExistsForPushTargetManager(ctx, params)
		if err != nil || exists {
			t.Fatalf("%s stream existence=%v err=%v, want false", name, exists, err)
		}
	}
	deletedList, err := queries.ListPushTargets(ctx, ListPushTargetsParams{StreamID: deletedStreamID, TenantID: tenantID, UserID: ownerID, TenantManager: true})
	if err != nil || len(deletedList) != 0 {
		t.Fatalf("soft-deleted stream list rows=%d err=%v, want none", len(deletedList), err)
	}
	deletedUpdate := denied
	deletedUpdate.ID = deletedTargetID
	deletedUpdate.UserID = ownerID
	if _, err := queries.UpdatePushTargetFields(ctx, deletedUpdate); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("soft-deleted stream update error = %v, want sql.ErrNoRows", err)
	}

	allowed := denied
	allowed.Name = "Managed"
	allowed.TenantManager = true
	if row, err := queries.UpdatePushTargetFields(ctx, allowed); err != nil || row.Name != "Managed" {
		t.Fatalf("tenant-manager update row=%+v err=%v", row, err)
	}
	allowedDelete := deniedDelete
	allowedDelete.TenantManager = true
	if gotStreamID, err := queries.DeletePushTarget(ctx, allowedDelete); err != nil || gotStreamID != streamID {
		t.Fatalf("tenant-manager delete stream=%q err=%v", gotStreamID, err)
	}
}

func TestDVRRegistrationSnapshotsReadyWebhookAuthority_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const tenantID = "10000000-0000-0000-0000-000000000001"
	const userID = "20000000-0000-0000-0000-000000000001"
	const streamID = "25000000-0000-0000-0000-000000000001"
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (
    id, tenant_id, user_id, stream_key, playback_id, internal_name, title,
    requires_auth, playback_policy, playback_webhook_secret_enc
) VALUES ($1, $2, $3, 'dvr-webhook-key', 'dvr-parent-playback', 'dvr-parent',
          'DVR parent', true, '{"type":"webhook","webhook":{"url":"https://auth.invalid"}}'::jsonb,
          'encrypted-webhook-secret')`, streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	queries := New(db)
	if err := queries.InsertDVRRegistration(ctx, InsertDVRRegistrationParams{
		ID: "30000000-0000-0000-0000-000000000001", TenantID: tenantID, UserID: userID,
		StreamID: streamID, DvrHash: "dvr-webhook-hash", InternalName: "dvr-webhook-internal",
		PlaybackID: "dvr-webhook-playback", StreamInternalName: "dvr-parent",
	}); err != nil {
		t.Fatal(err)
	}
	row, err := queries.LookupDVRPolicyByInternalName(ctx, "dvr-webhook-internal")
	if err != nil {
		t.Fatal(err)
	}
	var ready bool
	if err := db.QueryRowContext(ctx, `SELECT playback_authority_ready FROM commodore.dvr_recordings WHERE dvr_hash='dvr-webhook-hash'`).Scan(&ready); err != nil {
		t.Fatal(err)
	}
	if !ready || !strings.Contains(row.PlaybackPolicy, `"type": "webhook"`) || row.PlaybackWebhookSecretEnc != "encrypted-webhook-secret" {
		t.Fatalf("DVR snapshot ready=%v policy=%q secret=%q", ready, row.PlaybackPolicy, row.PlaybackWebhookSecretEnc)
	}
}

func TestResolveVODByHashIdentifiesChapterParent_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const tenantID = "10000000-0000-0000-0000-000000000001"
	const userID = "20000000-0000-0000-0000-000000000001"
	const streamID = "25000000-0000-0000-0000-000000000001"
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title)
VALUES ($1, $2, $3, 'chapter-parent-key', 'chapter-parent-playback', 'chapter-live-parent', 'Parent')`, streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (
    tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id, stream_internal_name
) VALUES ($2, $3, $1, 'chapter-parent-dvr', 'chapter-parent-dvr-internal',
          'chapter-parent-dvr-playback', 'chapter-live-parent')`, streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ('chapter-id', $1, 'chapter-playback', 'chapter-artifact-hash', 'chapter-parent-dvr')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible
) VALUES ('40000000-0000-0000-0000-000000000001', $2, $3, $1,
          'chapter-artifact-hash', 'chapter-internal', 'chapter-playback', 'chapter.mkv',
          'dvr_chapter', 'chapter-id', false)`, streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	row, err := New(db).ResolveVODByHash(ctx, ResolveVODByHashParams{VodHash: "chapter-artifact-hash"})
	if err != nil {
		t.Fatal(err)
	}
	if row.ContentType != "chapter" || row.ParentStreamInternalName != "chapter-live-parent" {
		t.Fatalf("chapter hash resolution = kind:%q parent:%q", row.ContentType, row.ParentStreamInternalName)
	}
	// A lookup held to a customer finds the row for its owner only.
	const otherTenantID = "10000000-0000-0000-0000-0000000000ff"
	for caller, want := range map[string]error{tenantID: nil, otherTenantID: sql.ErrNoRows} {
		if _, err := New(db).ResolveVODByHash(ctx, ResolveVODByHashParams{
			VodHash: "chapter-artifact-hash", EnforceTenant: true, CallerTenantID: caller,
		}); !errors.Is(err, want) {
			t.Fatalf("VOD hash for tenant %s: %v, want %v", caller, err, want)
		}
		if _, err := New(db).ResolveIdentifierCatalog(ctx, ResolveIdentifierCatalogParams{
			Identifier: "chapter-artifact-hash", EnforceTenant: true, CallerTenantID: caller,
		}); !errors.Is(err, want) {
			t.Fatalf("identifier for tenant %s: %v, want %v", caller, err, want)
		}
	}
	// The identifier fallback attributes a chapter to its parent stream, as the
	// signed media authority does, so its playback analytics are kept.
	for _, identifier := range []string{"chapter-artifact-hash", "chapter-internal", "chapter-playback"} {
		resolved, err := New(db).ResolveIdentifierCatalog(ctx, ResolveIdentifierCatalogParams{Identifier: identifier})
		if err != nil {
			t.Fatalf("resolve %s: %v", identifier, err)
		}
		if resolved.StreamID != streamID {
			t.Fatalf("resolve %s: stream_id = %q, want the chapter's parent %s", identifier, resolved.StreamID, streamID)
		}
		if resolved.ArtifactHash != "chapter-artifact-hash" {
			t.Fatalf("resolve %s: artifact_hash = %q, want the chapter's own artifact", identifier, resolved.ArtifactHash)
		}
	}
}

func TestChapterPlaybackAuthorityDataMigration_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const tenantID = "10000000-0000-0000-0000-000000000001"
	const userID = "20000000-0000-0000-0000-000000000001"
	const streamID = "25000000-0000-0000-0000-000000000001"
	const chapterVODID = "40000000-0000-0000-0000-000000000001"
	const chapterID = "chapter0000000000000000000000001"
	const chapterHash = "chapterhash00000000000000000001"
	const dvrBackedChapterVODID = "40000000-0000-0000-0000-000000000002"
	const orphanChapterVODID = "40000000-0000-0000-0000-000000000003"
	const conflictingParentsChapterVODID = "40000000-0000-0000-0000-000000000004"
	const danglingDVRChapterVODID = "40000000-0000-0000-0000-000000000005"
	const unreadyDVRChapterVODID = "40000000-0000-0000-0000-000000000006"
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (
    id, tenant_id, user_id, stream_key, playback_id, internal_name, title,
    requires_auth, playback_policy
) VALUES ($1, $2, $3, 'legacy-chapter-key', 'legacy-parent-playback', 'live-parent',
          'Legacy parent', true, '{"type":"jwt"}'::jsonb)`, streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	// Deliberately omit DVR and chapter-playback registry rows. Legacy chapter
	// VODs must inherit directly through stream_id; requiring a dvr_hash bridge
	// would make this row invisible to both the migration and its verifier.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
	    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
	    origin_type, origin_id, library_visible, requires_auth
) VALUES ($1, $2, $3, $4, $5, 'chapter-vod', 'chapter-playback', 'chapter.mp4',
	      'dvr_chapter', $6, false, false)`, chapterVODID, tenantID, userID, streamID, chapterHash, chapterID); err != nil {
		t.Fatal(err)
	}
	// The stream row may already be gone while the DVR snapshot and chapter
	// identity remain. In that state the DVR is the nearest surviving policy
	// authority and must win over the legacy stream fallback.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (
    tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id,
    stream_internal_name, requires_auth, playback_policy, playback_authority_ready
) VALUES ($1, $2, '25000000-0000-0000-0000-000000000099',
          'dvrhash00000000000000000000002', 'orphan-dvr', 'orphan-dvr-playback',
          'deleted-parent', true, '{"type":"webhook"}'::jsonb, true)`, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback
    (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ('chapter0000000000000000000000002', $1,
        'chapter-dvr-playback', 'chapterhash00000000000000000002',
        'dvrhash00000000000000000000002')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy
) VALUES ($1, $2, $3, '25000000-0000-0000-0000-000000000099',
          'chapterhash00000000000000000002', 'dvr-backed-chapter',
          'chapter-dvr-playback', 'chapter-dvr.mkv', 'dvr_chapter',
          'chapter0000000000000000000000002', false, false, '{"type":"public"}'::jsonb)`,
		dvrBackedChapterVODID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	// If neither parent survives, the only safe repair is an explicit
	// fail-closed policy. The row must not remain permanently unverifiable.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy
) VALUES ($1, $2, $3, '25000000-0000-0000-0000-000000000098',
          'chapterhash00000000000000000003', 'fully-orphan-chapter',
          'chapter-orphan-playback', 'chapter-orphan.mkv', 'dvr_chapter',
          'chapter0000000000000000000000003', false, false, '{"type":"public"}'::jsonb)`,
		orphanChapterVODID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	// When both parents exist, every policy field must come from the same
	// nearest authority (the DVR snapshot), never a stream/DVR mixture.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (
    tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id,
    stream_internal_name, requires_auth, playback_policy, playback_authority_ready
) VALUES ($1, $2, $3, 'dvrhash00000000000000000000004', 'conflict-dvr',
          'conflict-dvr-playback', 'live-parent', false, '{"type":"public"}'::jsonb, true)`, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback
    (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ('chapter0000000000000000000000004', $1,
        'chapter-conflict-playback', 'chapterhash00000000000000000004',
        'dvrhash00000000000000000000004')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy
) VALUES ($1, $2, $3, $4, 'chapterhash00000000000000000004', 'conflict-chapter',
          'chapter-conflict-playback', 'chapter-conflict.mkv', 'dvr_chapter',
          'chapter0000000000000000000000004', false, true, '{"type":"jwt"}'::jsonb)`,
		conflictingParentsChapterVODID, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	// A chapter identity that names a missing DVR must not silently inherit
	// from the stream. Runtime policy cascades treat the DVR linkage as
	// authoritative, so migration converges the dangling row to fail-closed.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback
    (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ('chapter0000000000000000000000005', $1,
        'chapter-dangling-playback', 'chapterhash00000000000000000005',
        'missingdvr000000000000000000005')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy
) VALUES ($1, $2, $3, $4, 'chapterhash00000000000000000005', 'dangling-dvr-chapter',
          'chapter-dangling-playback', 'chapter-dangling.mkv', 'dvr_chapter',
          'chapter0000000000000000000000005', false, false, '{"type":"public"}'::jsonb)`,
		danglingDVRChapterVODID, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	// A rolling old replica can insert a DVR after the DVR migration completed,
	// before its playback-authority snapshot is ready. The chapter migration
	// must use the parent stream until that readiness bit flips.
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (
    tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id,
    stream_internal_name, requires_auth, playback_policy, playback_authority_ready
) VALUES ($1, $2, $3, 'dvrhash00000000000000000000006', 'unready-dvr',
          'unready-dvr-playback', 'live-parent', false, '{"type":"public"}'::jsonb, false)`, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_chapter_playback
    (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ('chapter0000000000000000000000006', $1,
        'chapter-unready-playback', 'chapterhash00000000000000000006',
        'dvrhash00000000000000000000006')`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy
) VALUES ($1, $2, $3, $4, 'chapterhash00000000000000000006', 'unready-dvr-chapter',
          'chapter-unready-playback', 'chapter-unready.mkv', 'dvr_chapter',
          'chapter0000000000000000000000006', false, false, '{"type":"public"}'::jsonb)`,
		unreadyDVRChapterVODID, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}
	var scanned, changed, skipped int64
	if err := db.QueryRowContext(ctx, chapterBackfillSQL(t), 100).Scan(&scanned, &changed, &skipped); err != nil {
		t.Fatal(err)
	}
	var requiresAuth bool
	var policy string
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy::text FROM commodore.vod_assets WHERE id=$1`, chapterVODID).Scan(&requiresAuth, &policy); err != nil {
		t.Fatal(err)
	}
	if scanned != 6 || changed != 6 || skipped != 0 || !requiresAuth || policy != `{"type": "jwt"}` {
		t.Fatalf("chapter migration = scanned:%d changed:%d skipped:%d auth:%v policy:%q", scanned, changed, skipped, requiresAuth, policy)
	}
	var dvrRequiresAuth, orphanRequiresAuth bool
	var dvrPolicy string
	var orphanPolicy sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy::text FROM commodore.vod_assets WHERE id=$1`, dvrBackedChapterVODID).
		Scan(&dvrRequiresAuth, &dvrPolicy); err != nil {
		t.Fatal(err)
	}
	if !dvrRequiresAuth || dvrPolicy != `{"type": "webhook"}` {
		t.Fatalf("DVR-backed orphan chapter auth=%v policy=%q, want true/webhook", dvrRequiresAuth, dvrPolicy)
	}
	var conflictRequiresAuth bool
	var conflictPolicy string
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy::text FROM commodore.vod_assets WHERE id=$1`, conflictingParentsChapterVODID).
		Scan(&conflictRequiresAuth, &conflictPolicy); err != nil {
		t.Fatal(err)
	}
	if conflictRequiresAuth || conflictPolicy != `{"type": "public"}` {
		t.Fatalf("conflicting-parent chapter auth=%v policy=%q, want DVR snapshot false/public", conflictRequiresAuth, conflictPolicy)
	}
	var danglingRequiresAuth bool
	var danglingPolicy sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy::text FROM commodore.vod_assets WHERE id=$1`, danglingDVRChapterVODID).
		Scan(&danglingRequiresAuth, &danglingPolicy); err != nil {
		t.Fatal(err)
	}
	if !danglingRequiresAuth || !danglingPolicy.Valid || danglingPolicy.String != `{"type": "jwt"}` {
		t.Fatalf("dangling-DVR chapter auth=%v policy=%v, want stream fallback true/JWT", danglingRequiresAuth, danglingPolicy)
	}
	var unreadyRequiresAuth bool
	var unreadyPolicy string
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy::text FROM commodore.vod_assets WHERE id=$1`, unreadyDVRChapterVODID).
		Scan(&unreadyRequiresAuth, &unreadyPolicy); err != nil {
		t.Fatal(err)
	}
	if !unreadyRequiresAuth || unreadyPolicy != `{"type": "jwt"}` {
		t.Fatalf("unready-DVR chapter auth=%v policy=%q, want stream fallback true/JWT", unreadyRequiresAuth, unreadyPolicy)
	}
	if err := db.QueryRowContext(ctx, `SELECT requires_auth, playback_policy::text FROM commodore.vod_assets WHERE id=$1`, orphanChapterVODID).
		Scan(&orphanRequiresAuth, &orphanPolicy); err != nil {
		t.Fatal(err)
	}
	if !orphanRequiresAuth || orphanPolicy.Valid {
		t.Fatalf("fully orphaned chapter auth=%v policy=%v, want fail-closed true/NULL", orphanRequiresAuth, orphanPolicy)
	}
}

func TestChapterPlaybackAuthorityBackfillDoesNotOverwriteConcurrentPolicyCascade_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const tenantID = "10000000-0000-0000-0000-000000000001"
	const userID = "20000000-0000-0000-0000-000000000001"
	const streamID = "25000000-0000-0000-0000-000000000001"
	const chapterVODID = "40000000-0000-0000-0000-000000000001"
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (
    id, tenant_id, user_id, stream_key, playback_id, internal_name, title,
    requires_auth, playback_policy
) VALUES ($1, $2, $3, 'concurrent-policy-key', 'concurrent-policy-playback',
          'concurrent-policy-stream', 'Concurrent policy stream', false,
          '{"type":"public"}'::jsonb)`, streamID, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.vod_assets (
    id, tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy
) VALUES ($1, $2, $3, $4, 'concurrentchapterhash00000000001',
          'concurrent-chapter', 'concurrent-chapter-playback', 'chapter.mkv',
          'dvr_chapter', 'concurrent-chapter-id', false, true, '{"type":"jwt"}'::jsonb)`,
		chapterVODID, tenantID, userID, streamID); err != nil {
		t.Fatal(err)
	}

	policyTx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The stream change writes the stream, then the chapters no recording
	// decides; this chapter has no recording link, so it follows the stream.
	policyQueries := New(policyTx)
	newSecret := sql.NullString{String: "new-secret", Valid: true}
	if _, err := policyQueries.SetStreamPlaybackPolicy(ctx, SetStreamPlaybackPolicyParams{
		RequiresAuth: true, PlaybackPolicy: `{"type":"webhook"}`, WebhookSecret: newSecret,
		StreamID: streamID, TenantID: tenantID,
	}); err != nil {
		_ = policyTx.Rollback()
		t.Fatal(err)
	}
	unowned, err := policyQueries.ListUnownedStreamChapters(ctx, ListUnownedStreamChaptersParams{StreamID: streamID, TenantID: tenantID})
	if err != nil || len(unowned) != 1 || unowned[0].RecordingMissing {
		_ = policyTx.Rollback()
		t.Fatalf("unowned chapters = %+v, err = %v, want the one unlinked chapter", unowned, err)
	}
	if written, err := policyQueries.SetChaptersPlaybackPolicy(ctx, SetChaptersPlaybackPolicyParams{
		Hashes: []string{unowned[0].VodHash}, TenantID: tenantID, RequiresAuth: true,
		PlaybackPolicy: sql.NullString{String: `{"type":"webhook"}`, Valid: true}, WebhookSecret: newSecret,
	}); err != nil || written != 1 {
		_ = policyTx.Rollback()
		t.Fatalf("chapter policy written = %d, err = %v", written, err)
	}

	// The policy transaction owns the chapter row. The backfill sees the old
	// committed snapshot, but SKIP LOCKED must prevent that snapshot from
	// becoming a stale write while the runtime cascade is in flight.
	var scanned, changed, skipped int64
	if err := db.QueryRowContext(ctx, chapterBackfillSQL(t), 100).
		Scan(&scanned, &changed, &skipped); err != nil {
		_ = policyTx.Rollback()
		t.Fatal(err)
	}
	if scanned != 0 || changed != 0 || skipped != 0 {
		_ = policyTx.Rollback()
		t.Fatalf("concurrent backfill scanned=%d changed=%d skipped=%d, want locked row skipped", scanned, changed, skipped)
	}
	if err := policyTx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := db.QueryRowContext(ctx, chapterBackfillSQL(t), 100).
		Scan(&scanned, &changed, &skipped); err != nil {
		t.Fatal(err)
	}
	if scanned != 0 || changed != 0 || skipped != 0 {
		t.Fatalf("post-cascade backfill scanned=%d changed=%d skipped=%d, want no stale repair", scanned, changed, skipped)
	}
	var requiresAuth bool
	var policy string
	var secret sql.NullString
	if err := db.QueryRowContext(ctx, `
SELECT requires_auth, playback_policy::text, playback_webhook_secret_enc
FROM commodore.vod_assets WHERE id=$1`, chapterVODID).Scan(&requiresAuth, &policy, &secret); err != nil {
		t.Fatal(err)
	}
	if !requiresAuth || policy != `{"type": "webhook"}` || !secret.Valid || secret.String != "new-secret" {
		t.Fatalf("chapter authority after concurrent cascade: auth=%v policy=%q secret=%v", requiresAuth, policy, secret)
	}
}

func TestUpsertChapterPlaybackIDRejectsCrossTenantCollision_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	queries := New(db)
	first := UpsertChapterPlaybackIDParams{
		ChapterID: "shared-chapter", TenantID: "10000000-0000-0000-0000-000000000001",
		PlaybackID: "tenant-a-playback", ArtifactHash: "tenant-a-hash", DvrHash: "tenant-a-dvr",
	}
	if _, err := queries.UpsertChapterPlaybackID(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := UpsertChapterPlaybackIDParams{
		ChapterID: first.ChapterID, TenantID: "10000000-0000-0000-0000-000000000002",
		PlaybackID: "tenant-b-playback", ArtifactHash: "tenant-b-hash", DvrHash: "tenant-b-dvr",
	}
	if _, err := queries.UpsertChapterPlaybackID(ctx, second); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-tenant upsert error = %v, want sql.ErrNoRows", err)
	}
	var tenantID, playbackID, artifactHash, dvrHash string
	if err := db.QueryRowContext(ctx, `
		SELECT tenant_id::text, playback_id, artifact_hash, dvr_hash
		FROM commodore.dvr_chapter_playback WHERE chapter_id = $1
	`, first.ChapterID).Scan(&tenantID, &playbackID, &artifactHash, &dvrHash); err != nil {
		t.Fatal(err)
	}
	if tenantID != first.TenantID || playbackID != first.PlaybackID || artifactHash != first.ArtifactHash || dvrHash != first.DvrHash {
		t.Fatalf("cross-tenant collision mutated owner row: tenant=%q playback=%q artifact=%q dvr=%q", tenantID, playbackID, artifactHash, dvrHash)
	}
}

func TestGeneratedQueryCatalogPrepares_RealYugabyte(t *testing.T) {
	prepareCommodoreQueryCatalog(t, startCommodoreQueryCatalogRealYugabyte(t))
}

func prepareCommodoreQueryCatalog(t *testing.T, db *sql.DB) {
	t.Helper()
	queries := commodoreGeneratedQueries(t)
	assertCommodoreCatalogMatchesQuerySources(t, queries)
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for index, query := range queries {
		name := fmt.Sprintf("commodore_contract_%d", index)
		if _, err := conn.ExecContext(ctx, "PREPARE "+name+" AS "+query.sql); err != nil {
			t.Fatalf("prepare %s from %s: %v\n%s", query.name, query.file, err, query.sql)
		}
		if _, err := conn.ExecContext(ctx, "DEALLOCATE "+name); err != nil {
			t.Fatalf("deallocate %s: %v", query.name, err)
		}
	}
}

func TestArtifactCreationCommandAckLease_RealPG(t *testing.T) {
	verifyArtifactCreationCommandAckLease(t, startCommodoreQueryCatalogRealPG(t))
}

func TestArtifactCreationCommandAckLease_RealYugabyte(t *testing.T) {
	verifyArtifactCreationCommandAckLease(t, startCommodoreQueryCatalogRealYugabyte(t))
}

func verifyArtifactCreationCommandAckLease(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	const tenantID = "11111111-1111-1111-1111-111111111111"
	for i := 0; i < 6; i++ {
		requestID := fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
		if _, err := db.ExecContext(ctx, `INSERT INTO commodore.artifact_creation_intents
			(tenant_id, kind, artifact_hash, request_id, origin_cluster_id, status, command_ack_pending)
			VALUES ($1::uuid, 'clip', $2, $3::uuid, 'cluster-a', 'committed', TRUE)`, tenantID, fmt.Sprintf("lease-hash-%d", i), requestID); err != nil {
			t.Fatal(err)
		}
	}
	queries := New(db)
	claim := func(token string, limit int32) []ClaimArtifactCreationCommandAcksRow {
		rows, err := queries.ClaimArtifactCreationCommandAcks(ctx, ClaimArtifactCreationCommandAcksParams{
			LeaseInterval: "2 minutes", LeaseToken: token, BatchSize: limit,
		})
		if err != nil {
			t.Fatalf("claim %s: %v", token, err)
		}
		return rows
	}
	tokenA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	tokenB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	first := claim(tokenA, 3)
	second := claim(tokenB, 3)
	if len(first) != 3 || len(second) != 3 {
		t.Fatalf("claim sizes = %d, %d, want 3, 3", len(first), len(second))
	}
	claimed := make(map[string]bool, len(first))
	for _, row := range first {
		claimed[row.ArtifactHash] = true
	}
	for _, row := range second {
		if claimed[row.ArtifactHash] {
			t.Fatalf("second replica reclaimed live lease for %s", row.ArtifactHash)
		}
	}
	if rows := claim("cccccccc-cccc-cccc-cccc-cccccccccccc", 6); len(rows) != 0 {
		t.Fatalf("fully leased catalog returned %d rows", len(rows))
	}
	if _, err := db.ExecContext(ctx, `UPDATE commodore.artifact_creation_intents
		SET command_ack_leased_until = NOW() - INTERVAL '1 second'
		WHERE command_ack_lease_token = $1::uuid`, tokenA); err != nil {
		t.Fatal(err)
	}
	tokenC := "cccccccc-cccc-cccc-cccc-cccccccccccc"
	reclaimed := claim(tokenC, 6)
	if len(reclaimed) != 3 {
		t.Fatalf("reclaimed rows = %d, want 3", len(reclaimed))
	}
	target := reclaimed[0]
	stale := BackoffArtifactCreationCommandAckParams{
		TenantID: target.TenantID, Kind: target.Kind, ArtifactHash: target.ArtifactHash, LeaseToken: tokenA,
	}
	if err := queries.BackoffArtifactCreationCommandAck(ctx, stale); err != nil {
		t.Fatal(err)
	}
	var currentToken sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT command_ack_lease_token::text FROM commodore.artifact_creation_intents
		WHERE tenant_id=$1::uuid AND kind=$2 AND artifact_hash=$3`, target.TenantID, target.Kind, target.ArtifactHash).Scan(&currentToken); err != nil {
		t.Fatal(err)
	}
	if currentToken.String != tokenC {
		t.Fatalf("stale worker changed current lease token to %q", currentToken.String)
	}
	stale.LeaseToken = tokenC
	if err := queries.BackoffArtifactCreationCommandAck(ctx, stale); err != nil {
		t.Fatal(err)
	}
	var attempts int
	var leaseCleared bool
	if err := db.QueryRowContext(ctx, `SELECT command_ack_attempts, command_ack_lease_token IS NULL
		FROM commodore.artifact_creation_intents WHERE tenant_id=$1::uuid AND kind=$2 AND artifact_hash=$3`, target.TenantID, target.Kind, target.ArtifactHash).Scan(&attempts, &leaseCleared); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 || !leaseCleared {
		t.Fatalf("backoff attempts=%d leaseCleared=%t", attempts, leaseCleared)
	}
	clear := reclaimed[1]
	if err := queries.ClearArtifactCreationCommandAck(ctx, ClearArtifactCreationCommandAckParams{
		TenantID: clear.TenantID, Kind: clear.Kind, ArtifactHash: clear.ArtifactHash, LeaseToken: tokenC,
	}); err != nil {
		t.Fatal(err)
	}
	var pending bool
	if err := db.QueryRowContext(ctx, `SELECT command_ack_pending FROM commodore.artifact_creation_intents
		WHERE tenant_id=$1::uuid AND kind=$2 AND artifact_hash=$3`, clear.TenantID, clear.Kind, clear.ArtifactHash).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending {
		t.Fatal("current lease owner did not clear acknowledgement obligation")
	}
}

func TestManualQueryAdapters_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx := context.Background()
	const (
		tenantID = "11111111-1111-1111-1111-111111111111"
		userID   = "22222222-2222-2222-2222-222222222222"
		streamID = "33333333-3333-3333-3333-333333333333"
		vodID    = "44444444-4444-4444-4444-444444444444"
	)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO commodore.users (id, tenant_id, email, password_hash, is_active)
		VALUES ($1::uuid, $2::uuid, 'adapter@example.com', 'x', TRUE)
	`, userID, tenantID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO commodore.streams
		    (id, tenant_id, user_id, internal_name, stream_key, playback_id, ingest_mode, title)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'adapter-stream', 'adapter-key', 'adapter-playback', 'push', 'Adapter stream')
	`, streamID, tenantID, userID); err != nil {
		t.Fatalf("seed stream: %v", err)
	}

	queries := New(db)
	affected, refused, err := queries.ApplyActiveIngestPlacementBatch(ctx, ActiveIngestPlacementBatchParams{
		TenantIDs: []string{tenantID}, InternalNames: []string{"adapter-stream"},
		ClaimTokens: []string{"adapter-claim"}, ClusterIDs: []string{"media-eu"},
		LeaseSeconds: 60, Renew: true,
	})
	if err != nil || affected != 1 || len(refused) != 0 {
		t.Fatalf("renew placement: affected=%d refused=%v err=%v", affected, refused, err)
	}
	affected, refused, err = queries.ApplyActiveIngestPlacementBatch(ctx, ActiveIngestPlacementBatchParams{
		TenantIDs: []string{tenantID}, InternalNames: []string{"adapter-stream"},
		ClaimTokens: []string{"adapter-claim"}, ClusterIDs: []string{"media-eu"}, Renew: false,
	})
	if err != nil || affected != 1 || len(refused) != 0 {
		t.Fatalf("release placement: affected=%d refused=%v err=%v", affected, refused, err)
	}

	if err := queries.InsertVODUploadRegistration(ctx, InsertVODUploadRegistrationParams{
		ID: vodID, TenantID: tenantID, UserID: userID, VodHash: "adapter-vod",
		InternalName: "vod+adapter", PlaybackID: "adapter-vod-playback",
		Title:       sql.NullString{String: "Adapter VOD", Valid: true},
		Description: sql.NullString{String: "contract", Valid: true},
		Filename:    "adapter.mp4", ContentType: sql.NullString{String: "video/mp4", Valid: true},
		SizeBytes:       sql.NullInt64{Int64: 123, Valid: true},
		OriginClusterID: sql.NullString{String: "media-eu", Valid: true},
	}); err != nil {
		t.Fatalf("insert VOD registration: %v", err)
	}
	resolvedStream, err := queries.ResolveIdentifierCatalog(ctx, ResolveIdentifierCatalogParams{
		IncludeIds: true,
		Identifier: streamID,
	})
	if err != nil {
		t.Fatalf("resolve stream identifier: %v", err)
	}
	if resolvedStream.IdentifierType != "stream_id" || resolvedStream.StreamID != streamID || resolvedStream.TenantID != tenantID || resolvedStream.ArtifactHash != "" {
		t.Fatalf("unexpected resolved stream: %+v", resolvedStream)
	}
	resolvedVOD, err := queries.ResolveIdentifierCatalog(ctx, ResolveIdentifierCatalogParams{
		Identifier: "adapter-vod",
	})
	if err != nil {
		t.Fatalf("resolve VOD identifier: %v", err)
	}
	if resolvedVOD.IdentifierType != "vod" || resolvedVOD.TenantID != tenantID || resolvedVOD.UserID != userID || resolvedVOD.StreamID != "" || resolvedVOD.ArtifactHash != "adapter-vod" {
		t.Fatalf("unexpected resolved VOD: %+v", resolvedVOD)
	}
	catalog, err := queries.ListStorageArtifactCatalog(ctx, StorageArtifactFilter{
		TenantID: tenantID, SortField: "created_at", SortDirection: "DESC", Limit: 25,
	})
	if err != nil {
		t.Fatalf("list storage catalog: %v", err)
	}
	if catalog.Total != 1 || len(catalog.Rows) != 1 || catalog.Rows[0].ArtifactHash != "adapter-vod" || catalog.KindCounts["vod"] != 1 {
		t.Fatalf("unexpected storage catalog: total=%d rows=%+v facets=%v", catalog.Total, catalog.Rows, catalog.KindCounts)
	}
}

// An uploaded VOD's source object syncs before its processing job ends; the
// catalog must keep reporting it processing until the lifecycle is terminal.
func TestStorageArtifactStatusFollowsInProgressLifecycleOverSync_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx := context.Background()
	const (
		tenantID = "11111111-1111-1111-1111-111111111111"
		userID   = "22222222-2222-2222-2222-222222222222"
		vodID    = "44444444-4444-4444-4444-444444444444"
	)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO commodore.users (id, tenant_id, email, password_hash, is_active)
		VALUES ($1::uuid, $2::uuid, 'status@example.com', 'x', TRUE)
	`, userID, tenantID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	queries := New(db)
	if err := queries.InsertVODUploadRegistration(ctx, InsertVODUploadRegistrationParams{
		ID: vodID, TenantID: tenantID, UserID: userID, VodHash: "status-vod",
		InternalName: "vod+status", PlaybackID: "status-vod-playback", Filename: "status.mp4",
		OriginClusterID: sql.NullString{String: "media-eu", Valid: true},
	}); err != nil {
		t.Fatalf("insert VOD registration: %v", err)
	}

	cases := []struct {
		lifecycle sql.NullString
		synced    bool
		want      string
	}{
		{sql.NullString{String: "processing", Valid: true}, true, "processing"},
		{sql.NullString{String: "uploading", Valid: true}, true, "processing"},
		{sql.NullString{String: "ready", Valid: true}, true, "ready"},
		{sql.NullString{String: "ready", Valid: true}, false, "ready"},
		{sql.NullString{String: "failed", Valid: true}, true, "failed"},
		{sql.NullString{}, true, "ready"},
		{sql.NullString{}, false, "processing"},
	}
	for _, tc := range cases {
		syncStatus := "pending"
		if tc.synced {
			syncStatus = "synced"
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE commodore.vod_assets SET lifecycle_status = $2, is_synced = $3, sync_status = $4
			WHERE id = $1::uuid
		`, vodID, tc.lifecycle, tc.synced, syncStatus); err != nil {
			t.Fatalf("set lifecycle %v synced=%v: %v", tc.lifecycle, tc.synced, err)
		}
		catalog, err := queries.ListStorageArtifactCatalog(ctx, StorageArtifactFilter{
			TenantID: tenantID, ArtifactHashes: []string{"status-vod"},
			SortField: "created_at", SortDirection: "DESC", Limit: 1,
		})
		if err != nil {
			t.Fatalf("list storage catalog: %v", err)
		}
		if len(catalog.Rows) != 1 {
			t.Fatalf("lifecycle %v synced=%v: rows=%+v", tc.lifecycle, tc.synced, catalog.Rows)
		}
		if got := catalog.Rows[0].Status.String; got != tc.want {
			t.Fatalf("lifecycle %v synced=%v: status %q, want %q", tc.lifecycle, tc.synced, got, tc.want)
		}
	}
}

// assertCommodoreCatalogMatchesQuerySources requires the parsed constants to
// name exactly the queries declared in the sqlc sources, so a parser that
// misses constants cannot shrink the set of queries the catalog test prepares.
func assertCommodoreCatalogMatchesQuerySources(t *testing.T, queries []commodoreGeneratedQuery) {
	t.Helper()
	generated := make(map[string]int, len(queries))
	for _, query := range queries {
		generated[sqlcQueryName(t, query.file, query.sql)]++
	}
	paths, err := filepath.Glob("../queries/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("found no sqlc query sources in ../queries")
	}
	declared := map[string]int{}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(content), "\n") {
			if strings.HasPrefix(line, "-- name:") {
				declared[sqlcQueryName(t, path, line)]++
			}
		}
	}
	for name, count := range declared {
		if generated[name] != count {
			t.Errorf("query %s is declared %d times in ../queries but parsed %d times from the generated constants", name, count, generated[name])
		}
	}
	for name, count := range generated {
		if declared[name] == 0 {
			t.Errorf("generated query %s (%d constants) has no declaration in ../queries", name, count)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

func sqlcQueryName(t *testing.T, file, text string) string {
	t.Helper()
	header, _, _ := strings.Cut(text, "\n")
	fields := strings.Fields(strings.TrimPrefix(header, "-- name:"))
	if len(fields) == 0 {
		t.Fatalf("%s: sqlc header without a query name: %q", file, header)
	}
	return fields[0]
}

type commodoreGeneratedQuery struct {
	file string
	name string
	sql  string
}

func commodoreGeneratedQueries(t *testing.T) []commodoreGeneratedQuery {
	t.Helper()
	paths, err := filepath.Glob("*.sql.go")
	if err != nil {
		t.Fatal(err)
	}
	var queries []commodoreGeneratedQuery
	for _, path := range paths {
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, specification := range general.Specs {
				value, ok := specification.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for index, expression := range value.Values {
					literal, ok := expression.(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						continue
					}
					querySQL, err := strconv.Unquote(literal.Value)
					if err != nil {
						t.Fatal(err)
					}
					if !strings.HasPrefix(querySQL, "-- name:") {
						continue
					}
					queryName := "unknown"
					if index < len(value.Names) {
						queryName = value.Names[index].Name
					}
					queries = append(queries, commodoreGeneratedQuery{file: path, name: queryName, sql: querySQL})
				}
			}
		}
	}
	return queries
}

func startCommodoreQueryCatalogRealPG(t *testing.T) *sql.DB {
	t.Helper()
	schema, err := dbsql.Content.ReadFile("schema/commodore.sql")
	if err != nil {
		t.Fatal(err)
	}
	if conn, _, ok := dockerpg.OpenNativePostgresBaseline(t, "commodore", schema); ok {
		return conn
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-commodore-query-catalog-realpg-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.PostgresImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, err := dockerpg.Run("run", "-d", "--name", name, "-P", "-e", "POSTGRES_PASSWORD=harness", image); err != nil {
		t.Fatalf("docker run: %v\n%s", err, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", fmt.Sprintf("postgres://postgres:harness@127.0.0.1:%s/postgres?sslmode=disable", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := dockerpg.WaitReady(db, name); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func startCommodoreQueryCatalogRealYugabyte(t *testing.T) *sql.DB {
	t.Helper()
	if db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "commodore", "commodore"); ok {
		return db
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := fmt.Sprintf("fw-commodore-query-catalog-yb-%d", time.Now().UnixNano())
	t.Cleanup(func() { _, _ = dockerpg.CLI("rm", "-fv", name) })
	image, err := dockerpg.YugabyteImage()
	if err != nil {
		t.Fatal(err)
	}
	if output, err := dockerpg.Run("run", "-d", "--name", name, "-P", "--hostname", name, image, "bash", "-c", `exec bin/yugabyted start --background=false --ui=false --advertise_address="$(hostname -i)" --tserver_flags=yb_enable_read_committed_isolation=true`); err != nil {
		t.Fatalf("docker run: %v\n%s", err, output)
	}
	port, err := dockerpg.DiscoverPublishedHostPort(name, "5433/tcp")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("postgres", fmt.Sprintf("postgres://yugabyte@127.0.0.1:%s/yugabyte?sslmode=disable", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := dockerpg.WaitReadyFor(db, name, 3*time.Minute); err != nil {
		t.Fatal(err)
	}
	schema, err := dbsql.Content.ReadFile("schema/commodore.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	return db
}

func chapterBackfillSQL(t *testing.T) string {
	t.Helper()
	return migrationSQLConstant(t, "chapter_playback_authority.go", "ChapterPlaybackAuthorityBatchSQL")
}

func migrationSQLConstant(t *testing.T, source, constant string) string {
	t.Helper()
	path := filepath.Join("..", "..", "datamigrations", source)
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		general, ok := declaration.(*ast.GenDecl)
		if !ok || general.Tok != token.CONST {
			continue
		}
		for _, spec := range general.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range value.Names {
				if name.Name != constant || i >= len(value.Values) {
					continue
				}
				literal, ok := value.Values[i].(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					t.Fatalf("%s is not a string literal", constant)
				}
				query, decodeErr := strconv.Unquote(literal.Value)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				return query
			}
		}
	}
	t.Fatalf("%s constant missing", constant)
	return ""
}

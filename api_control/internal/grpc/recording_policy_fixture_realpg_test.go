//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/google/uuid"
)

// policyState is the playback policy a row carries, compared by policy type.
type policyState struct {
	auth   bool
	typ    sql.NullString
	secret sql.NullString
}

func (p policyState) String() string {
	typ, secret := "NULL", "NULL"
	if p.typ.Valid {
		typ = p.typ.String
	}
	if p.secret.Valid {
		secret = p.secret.String
	}
	return fmt.Sprintf("auth=%v type=%s secret=%s", p.auth, typ, secret)
}

func validString(value string) sql.NullString { return sql.NullString{String: value, Valid: true} }

var (
	// policyA is what every row starts with; a change moves rows to policyB or policyC.
	policyA      = policyState{true, validString("jwt"), validString("secret-a")}
	policyB      = policyState{false, validString("public"), sql.NullString{}}
	policyC      = policyState{true, validString("webhook"), validString("secret-c")}
	policyClosed = policyState{true, sql.NullString{}, sql.NullString{}}
	valueB       = playbackPolicyValue{requiresAuth: false, policy: `{"type":"public"}`}
	valueC       = playbackPolicyValue{requiresAuth: true, policy: `{"type":"webhook"}`, secret: validString("secret-c")}
)

// policyFixture seeds one tenant's rows with unique names so several fixtures
// can share one database.
type policyFixture struct {
	t        *testing.T
	db       *sql.DB
	ctx      context.Context
	prefix   string
	tenantID string
	userID   string
}

func newPolicyFixture(t *testing.T, db *sql.DB) *policyFixture {
	t.Helper()
	return &policyFixture{t: t, db: db, ctx: context.Background(), prefix: uuid.NewString()[:8],
		tenantID: uuid.NewString(), userID: uuid.NewString()}
}

func (f *policyFixture) name(suffix string) string { return f.prefix + suffix }

func (f *policyFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.ctx, query, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
}

func (f *policyFixture) stream(tenantID, suffix string) string {
	f.t.Helper()
	id := uuid.NewString()
	f.exec(`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title,
    requires_auth, playback_policy, playback_webhook_secret_enc)
VALUES ($1, $2, $3, $4::text || '-key', $4::text || '-pb', $4::text || '-in', 'policy fixture', true, '{"type":"jwt"}'::jsonb, 'secret-a')`,
		id, tenantID, f.userID, f.name(suffix))
	return id
}

type recordingSeed struct {
	status  sql.NullString
	ended   bool
	ready   bool
	deleted string // "", "tombstone"
}

// recording seeds a recording with policyA and returns its hash.
func (f *policyFixture) recording(tenantID, streamID, suffix string, seed recordingSeed) string {
	f.t.Helper()
	hash := f.name(suffix)
	f.exec(`INSERT INTO commodore.dvr_recordings (tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id,
    stream_internal_name, requires_auth, playback_policy, playback_webhook_secret_enc, playback_authority_ready,
    lifecycle_status, ended_at)
VALUES ($1, $2, $3, $4::text, $4::text || '-in', $4::text || '-pb', 'fixture', true, '{"type":"jwt"}'::jsonb, 'secret-a', $5, $6,
        CASE WHEN $7::boolean THEN NOW() END)`,
		tenantID, f.userID, streamID, hash, seed.ready, seed.status, seed.ended)
	if seed.deleted == "tombstone" {
		f.tombstone(tenantID, "dvr", hash)
	}
	return hash
}

// chapter seeds a chapter of streamID with policyA. A non-empty dvrHash links
// it to that recording; lifecycle "deleted" or a tombstone marks it deleted.
func (f *policyFixture) chapter(tenantID, streamID, dvrHash, suffix, lifecycle string, tombstoned bool) string {
	f.t.Helper()
	hash := f.name(suffix)
	if dvrHash != "" {
		f.exec(`INSERT INTO commodore.dvr_chapter_playback (chapter_id, tenant_id, playback_id, artifact_hash, dvr_hash)
VALUES ($1::text || '-id', $2, $1::text || '-pb', $1::text, $3)`, hash, tenantID, dvrHash)
	}
	f.exec(`INSERT INTO commodore.vod_assets (tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    origin_type, origin_id, library_visible, requires_auth, playback_policy, playback_webhook_secret_enc, lifecycle_status)
VALUES ($1, $2, $3, $4::text, $4::text || '-in', $4::text || '-pb', 'chapter.mkv', 'dvr_chapter', $4::text || '-id', false, true,
        '{"type":"jwt"}'::jsonb, 'secret-a', NULLIF($5, ''))`, tenantID, f.userID, streamID, hash, lifecycle)
	if tombstoned {
		f.tombstone(tenantID, "vod", hash)
	}
	return hash
}

func (f *policyFixture) upload(tenantID, streamID, suffix string) string {
	f.t.Helper()
	hash := f.name(suffix)
	f.exec(`INSERT INTO commodore.vod_assets (tenant_id, user_id, stream_id, vod_hash, internal_name, playback_id, filename,
    requires_auth, playback_policy, playback_webhook_secret_enc)
VALUES ($1, $2, $3, $4::text, $4::text || '-in', $4::text || '-pb', 'upload.mp4', true, '{"type":"jwt"}'::jsonb, 'secret-a')`,
		tenantID, f.userID, streamID, hash)
	return hash
}

func (f *policyFixture) clip(tenantID, streamID, suffix, lifecycle string, tombstoned bool) string {
	f.t.Helper()
	hash := f.name(suffix)
	f.exec(`INSERT INTO commodore.clips (tenant_id, user_id, stream_id, clip_hash, internal_name, playback_id, start_time, duration,
    requires_auth, playback_policy, playback_webhook_secret_enc, lifecycle_status)
VALUES ($1, $2, $3, $4::text, $4::text || '-in', $4::text || '-pb', 0, 1000, true, '{"type":"jwt"}'::jsonb, 'secret-a', NULLIF($5, ''))`,
		tenantID, f.userID, streamID, hash, lifecycle)
	if tombstoned {
		f.tombstone(tenantID, "clip", hash)
	}
	return hash
}

func (f *policyFixture) tombstone(tenantID, kind, hash string) {
	f.t.Helper()
	f.exec(`INSERT INTO commodore.artifact_catalog_tombstones (tenant_id, kind, artifact_hash, origin_cluster_id, deletion_revision)
VALUES ($1, $2, $3, 'media-1', 1)`, tenantID, kind, hash)
}

// state reads a row's policy; table is dvr_recordings, vod_assets or clips.
func readPolicyState(t *testing.T, db *sql.DB, table, hash string) policyState {
	t.Helper()
	column := map[string]string{"dvr_recordings": "dvr_hash", "vod_assets": "vod_hash", "clips": "clip_hash", "streams": "id::text"}[table]
	var state policyState
	if err := db.QueryRowContext(context.Background(), `SELECT requires_auth, playback_policy->>'type', playback_webhook_secret_enc
FROM commodore.`+table+` WHERE `+column+` = $1`, hash).Scan(&state.auth, &state.typ, &state.secret); err != nil {
		t.Fatalf("read %s %s: %v", table, hash, err)
	}
	return state
}

func expectPolicy(t *testing.T, db *sql.DB, table, hash, label string, want policyState) {
	t.Helper()
	if got := readPolicyState(t, db, table, hash); got != want {
		t.Errorf("%s (%s %s): %s, want %s", label, table, hash, got, want)
	}
}

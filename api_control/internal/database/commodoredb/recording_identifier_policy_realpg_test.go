//go:build schema_verify

package commodoredb

import (
	"context"
	"testing"
	"time"
)

// A recording answers access lookups with its own policy copy once it has one.
// A stream change no longer rewrites ended recordings, so the stream's value can
// be open while the recording stays protected; Foghorn's fallback must not read
// the stream's.
func TestResolveIdentifierCatalogUsesRecordingPolicy_RealPG(t *testing.T) {
	db := startCommodoreQueryCatalogRealPG(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const (
		tenantID        = "10000000-0000-0000-0000-0000000000a1"
		userID          = "20000000-0000-0000-0000-0000000000a1"
		publicStream    = "25000000-0000-0000-0000-0000000000a1"
		protectedStream = "25000000-0000-0000-0000-0000000000a2"
		missingStream   = "25000000-0000-0000-0000-0000000000a9"
	)
	if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title, requires_auth, playback_policy)
VALUES ($1, $3, $4, 'ident-public-key', 'ident-public-playback', 'ident-public', 'Public', false, '{"type":"public"}'::jsonb),
       ($2, $3, $4, 'ident-protected-key', 'ident-protected-playback', 'ident-protected', 'Protected', true, '{"type":"jwt"}'::jsonb)`,
		publicStream, protectedStream, tenantID, userID); err != nil {
		t.Fatal(err)
	}
	for _, recording := range []struct {
		hash, stream string
		requiresAuth bool
		ready        bool
	}{
		// Protected copy under a stream that later turned public.
		{"ident-protected-copy", publicStream, true, true},
		// Public copy under a stream that later turned protected.
		{"ident-public-copy", protectedStream, false, true},
		// No copy yet: the stream decides.
		{"ident-unready-public", publicStream, true, false},
		{"ident-unready-protected", protectedStream, false, false},
		// No copy and no stream: fails closed.
		{"ident-unready-orphan", missingStream, false, false},
	} {
		if _, err := db.ExecContext(ctx, `
INSERT INTO commodore.dvr_recordings (tenant_id, user_id, stream_id, dvr_hash, internal_name, playback_id, stream_internal_name,
    requires_auth, playback_authority_ready, lifecycle_status, ended_at)
VALUES ($1, $2, $3, $4::text, $4::text || '-internal', $4::text || '-playback', 'ident-parent', $5, $6, 'completed', NOW())`,
			tenantID, userID, recording.stream, recording.hash, recording.requiresAuth, recording.ready); err != nil {
			t.Fatal(err)
		}
	}
	queries := New(db)
	for _, want := range []struct {
		hash         string
		requiresAuth bool
	}{
		{"ident-protected-copy", true},
		{"ident-public-copy", false},
		{"ident-unready-public", false},
		{"ident-unready-protected", true},
		{"ident-unready-orphan", true},
	} {
		for kind, identifier := range map[string]string{
			"dvr_playback_id":   want.hash + "-playback",
			"dvr_internal_name": want.hash + "-internal",
			"dvr":               want.hash,
		} {
			row, err := queries.ResolveIdentifierCatalog(ctx, ResolveIdentifierCatalogParams{Identifier: identifier})
			if err != nil {
				t.Errorf("%s by %s: %v", want.hash, kind, err)
				continue
			}
			if row.IdentifierType != kind || row.ArtifactHash != want.hash {
				t.Errorf("%s by %s resolved as %s/%s", want.hash, kind, row.IdentifierType, row.ArtifactHash)
			}
			if row.RequiresAuth != want.requiresAuth {
				t.Errorf("%s by %s: requires_auth = %v, want %v", want.hash, kind, row.RequiresAuth, want.requiresAuth)
			}
		}
	}
}

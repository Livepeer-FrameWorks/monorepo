//go:build schema_verify

package control

import (
	"context"
	"database/sql"
	"testing"
)

// The heartbeat .dtsh check must select exactly the rows TriggerDtshSync can serve: a ready artifact whose
// processed output this cell froze under a persisted sync_object_key, still without its index. An uploaded
// VOD reads sync_status='synced' from the moment its SOURCE upload completes, while the edge is still
// processing it and already holds the processed output's .dtsh; a federated pointer reads 'synced' for the
// origin cell's copy and has no local descriptor. Neither may trigger an incremental sync.
func TestDtshTriggerEligibility_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prev := db
	SetDB(conn)
	t.Cleanup(func() { SetDB(prev) })

	ctx := context.Background()
	const tid = "11111111-1111-1111-1111-111111111111"

	seed := func(hash, artifactType, status, syncStatus string, objectKey sql.NullString, dtshSynced, federated bool) {
		t.Helper()
		if _, err := conn.Exec(`INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, sync_status, storage_location, sync_object_key, dtsh_synced, federated_pointer)
			VALUES ($1, $2, $3::uuid, $4, $5, 'local', $6, $7, $8)`,
			hash, artifactType, tid, status, syncStatus, objectKey, dtshSynced, federated); err != nil {
			t.Fatalf("seed %s: %v", hash, err)
		}
	}
	key := func(hash string) sql.NullString {
		return sql.NullString{String: "vod/" + tid + "/" + hash + "/" + hash + ".mkv", Valid: true}
	}
	none := sql.NullString{}

	cases := []struct {
		name, hash, artifactType, status, syncStatus string
		objectKey                                    sql.NullString
		dtshSynced, federated, want                  bool
	}{
		{"uploaded vod still processing after its source upload completed", "vod-processing", "vod", "processing", "synced", none, false, false, false},
		{"frozen ready vod without its index", "vod-frozen", "vod", "ready", "synced", key("vod-frozen"), false, false, true},
		{"frozen ready vod with its index", "vod-indexed", "vod", "ready", "synced", key("vod-indexed"), true, false, false},
		{"ready vod not yet frozen", "vod-pending", "vod", "ready", "pending", none, false, false, false},
		{"federated vod pointer to another cell's copy", "vod-pointer", "vod", "ready", "synced", none, false, true, false},
		{"frozen ready clip without its index", "clip-frozen", "clip", "ready", "synced", key("clip-frozen"), false, false, true},
		{"clip still processing", "clip-processing", "clip", "processing", "synced", none, false, false, false},
		{"federated clip pointer to another cell's copy", "clip-pointer", "clip", "ready", "synced", none, false, true, false},
	}
	for _, tc := range cases {
		seed(tc.hash, tc.artifactType, tc.status, tc.syncStatus, tc.objectKey, tc.dtshSynced, tc.federated)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got bool
			if tc.artifactType == "clip" {
				got = (&clipRepositoryDB{}).NeedsDtshSync(ctx, tc.hash)
			} else {
				got = (&artifactRepositoryDB{}).NeedsVODDtshSync(ctx, tc.hash)
			}
			if got != tc.want {
				t.Fatalf("needs .dtsh sync = %v, want %v", got, tc.want)
			}
		})
	}
}

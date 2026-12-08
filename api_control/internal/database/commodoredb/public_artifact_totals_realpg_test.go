//go:build schema_verify

package commodoredb

import (
	"testing"
)

func TestPublicArtifactTotalsCountEachPlayableArtifactOnceInItsHoldingCluster_RealPG(t *testing.T) {
	conn := startCommodoreQueryCatalogRealPG(t)
	const tenantA = "11000000-0000-4000-8000-0000000000a1"
	const tenantB = "11000000-0000-4000-8000-0000000000b1"
	n := 0
	vod := func(tenant, storage, origin, lifecycle, sync string, size int64, visible bool, originType string, expired bool) {
		t.Helper()
		n++
		hash := "pat-vod-" + string(rune('a'+n))
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO commodore.vod_assets
			(tenant_id, user_id, vod_hash, internal_name, playback_id, filename, storage_cluster_id, origin_cluster_id,
			 lifecycle_status, sync_status, size_bytes, library_visible, origin_type, retention_until)
			VALUES ($1::uuid, $1::uuid, $2::text, $2::text, $2::text, 'f.mp4', NULLIF($3, ''), NULLIF($4, ''), $5, NULLIF($6, ''), $7, $8, NULLIF($9, ''),
			        CASE WHEN $10::boolean THEN NOW() - INTERVAL '1 hour' ELSE NULL END)`,
			tenant, hash, storage, origin, lifecycle, sync, size, visible, originType, expired); err != nil {
			t.Fatalf("seed vod: %v", err)
		}
	}
	clip := func(tenant, storage, origin, lifecycle string, size int64) {
		t.Helper()
		n++
		hash := "pat-clip-" + string(rune('a'+n))
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO commodore.clips
			(tenant_id, user_id, stream_id, clip_hash, internal_name, playback_id, start_time, duration,
			 storage_cluster_id, origin_cluster_id, lifecycle_status, size_bytes)
			VALUES ($1::uuid, $1::uuid, $1::uuid, $2::text, $2::text, $2::text, 0, 1000, NULLIF($3, ''), NULLIF($4, ''), $5, $6)`,
			tenant, hash, storage, origin, lifecycle, size); err != nil {
			t.Fatalf("seed clip: %v", err)
		}
	}
	dvr := func(tenant, storage, origin, lifecycle string, size int64) {
		t.Helper()
		n++
		hash := "pat-dvr-" + string(rune('a'+n))
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO commodore.dvr_recordings
			(tenant_id, user_id, dvr_hash, internal_name, playback_id, stream_internal_name,
			 storage_cluster_id, origin_cluster_id, lifecycle_status, size_bytes)
			VALUES ($1::uuid, $1::uuid, $2::text, $2::text, $2::text, 'live', NULLIF($3, ''), NULLIF($4, ''), $5, $6)`,
			tenant, hash, storage, origin, lifecycle, size); err != nil {
			t.Fatalf("seed dvr: %v", err)
		}
	}

	// Counted on pub-a: two tenants, one stored elsewhere-origin, one origin-only.
	vod(tenantA, "pub-a", "", "ready", "synced", 100, true, "", false)
	vod(tenantB, "pub-a", "pub-b", "completed", "", 200, true, "", false)
	vod(tenantB, "", "pub-a", "ready", "", 50, true, "", false)
	// Not counted: deleted, failed, still processing, expired, lost, DVR chapter, private cluster.
	vod(tenantA, "pub-a", "", "deleted", "", 1000, true, "", false)
	vod(tenantA, "pub-a", "", "failed", "", 1000, true, "", false)
	vod(tenantA, "pub-a", "", "processing", "", 1000, true, "", false)
	vod(tenantA, "pub-a", "", "ready", "", 1000, true, "", true)
	vod(tenantA, "pub-a", "", "ready", "lost_local", 1000, true, "", false)
	vod(tenantA, "pub-a", "", "ready", "", 1000, false, "dvr_chapter", false)
	vod(tenantA, "private-c", "", "ready", "", 1000, true, "", false)

	clip(tenantA, "pub-a", "", "ready", 30)
	clip(tenantB, "", "pub-b", "ready", 70)
	clip(tenantB, "pub-b", "", "aborted", 1000)

	// A DVR stored on pub-b but recorded on pub-a counts once, on pub-b.
	dvr(tenantA, "pub-b", "pub-a", "completed_partial", 400)
	dvr(tenantB, "pub-b", "", "completed", 600)
	dvr(tenantB, "pub-b", "", "recording", 1000)

	rows, err := New(conn).GetPublicArtifactTotals(t.Context(), []string{"pub-a", "pub-b"})
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ cluster, kind string }
	got := map[key][2]int64{}
	for _, r := range rows {
		k := key{r.ClusterID, r.ArtifactType}
		if _, dup := got[k]; dup {
			t.Fatalf("cluster %s kind %s returned twice", r.ClusterID, r.ArtifactType)
		}
		got[k] = [2]int64{r.ArtifactCount, r.TotalBytes}
	}
	want := map[key][2]int64{
		{"pub-a", "vod"}:  {3, 350},
		{"pub-a", "clip"}: {1, 30},
		{"pub-b", "clip"}: {1, 70},
		{"pub-b", "dvr"}:  {2, 1000},
	}
	if len(got) != len(want) {
		t.Fatalf("totals = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Fatalf("%s %s = %v, want %v (all: %v)", k.cluster, k.kind, got[k], w, got)
		}
	}
}

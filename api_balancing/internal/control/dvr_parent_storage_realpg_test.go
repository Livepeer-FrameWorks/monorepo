//go:build schema_verify

package control

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
)

// A recording's parent row follows its segments into this cell's S3: the first uploaded segment moves it from
// pending to 's3'/'in_progress' on the local cluster and backend, and finalization settles it to 'synced' with the
// recording prefix as s3_url. Only then does cold-storage usage (the storageCost source) count the recording.
func TestDVRParentStorageSettles_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prevDB := db
	SetDB(conn)
	prevLocal := localClusterID
	SetLocalClusterID("cluster-eu")
	prevRetry := FinalizeRetrySeconds
	FinalizeRetrySeconds = 0
	t.Cleanup(func() {
		SetDB(prevDB)
		SetLocalClusterID(prevLocal)
		FinalizeRetrySeconds = prevRetry
	})
	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const hash = "recording-parent-storage"
	start := time.Now().UTC().Add(-90 * time.Second).Truncate(time.Second)
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, origin_cluster_id, dvr_start_dispatch, size_bytes)
		VALUES ($1, 'dvr', $2, 'recording', 'live-stream', 'cluster-eu', '{"node_id":"owner"}', 4096)`, hash, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_segments
		(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
		VALUES ($1, 'segment.ts', 1, $2::bigint, $2::bigint + 6000, 6000, 'dvr/segment.ts', 'pending')`, hash, start.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	type parentState struct {
		location, sync, cluster, backend, s3URL sql.NullString
		local                                   bool
	}
	readParent := func() parentState {
		t.Helper()
		var p parentState
		if err := conn.QueryRowContext(t.Context(), `SELECT storage_location, sync_status, storage_cluster_id, backend_id, s3_url, durable_backend_local
			FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&p.location, &p.sync, &p.cluster, &p.backend, &p.s3URL, &p.local); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := readParent(); p.sync.String != "pending" || p.local {
		t.Fatalf("fresh recording parent = %+v, want pending and not locally backed", p)
	}

	if err := MarkDVRSegmentUploaded(t.Context(), tenant, hash, "segment.ts", 2048); err != nil {
		t.Fatal(err)
	}
	p := readParent()
	if p.location.String != "s3" || p.sync.String != "in_progress" || p.cluster.String != "cluster-eu" ||
		p.backend.String != testCellBackendID || !p.local {
		t.Fatalf("parent after first upload = %+v, want s3/in_progress on cluster-eu with the cell backend", p)
	}

	if _, err := conn.ExecContext(t.Context(), `UPDATE foghorn.artifacts SET ended_at = $2 WHERE artifact_hash = $1`, hash, start.Add(80*time.Second)); err != nil {
		t.Fatal(err)
	}
	result, err := FinalizeDVR(t.Context(), hash, FinalizeOptions{ReportingNodeID: "owner", StartedAtUnix: start.Unix()})
	if err != nil || result.ArtifactStatus != "completed" {
		t.Fatalf("finalize = %+v, %v", result, err)
	}
	p = readParent()
	wantURL := "s3://bucket/" + tenant + "/live-stream/dvr/" + hash
	if p.sync.String != "synced" || p.location.String != "s3" || p.s3URL.String != wantURL || !p.local {
		t.Fatalf("parent after finalize = %+v, want synced with s3_url %q", p, wantURL)
	}

	usage, err := foghorndb.New(conn).ListColdStorageUsage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	counted := false
	for _, row := range usage {
		if row.TenantID == tenant && row.ArtifactType == "dvr" && row.TotalBytes > 0 {
			counted = true
		}
	}
	if !counted {
		t.Fatalf("cold storage usage %+v does not count the finalized recording", usage)
	}
}

// One statement marks several segments of a recording uploaded, each with its own size, leaves a
// segment it does not name pending, moves the parent to s3 as the single-segment mark does, and
// counts only the rows it changed, so a repeated report counts none.
func TestMarkDVRSegmentsUploadedMarksEachNamedSegmentWithItsSize_RealPG(t *testing.T) {
	conn := startRealPG(t)
	prevDB := db
	SetDB(conn)
	prevLocal := localClusterID
	SetLocalClusterID("cluster-eu")
	t.Cleanup(func() {
		SetDB(prevDB)
		SetLocalClusterID(prevLocal)
	})
	const tenant = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const hash = "recording-batch-marks"
	if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, origin_cluster_id, dvr_start_dispatch, size_bytes)
		VALUES ($1, 'dvr', $2, 'recording', 'live-stream', 'cluster-eu', '{"node_id":"owner"}', 0)`, hash, tenant); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"a.ts", "b.ts", "c.ts"} {
		if _, err := conn.ExecContext(t.Context(), `INSERT INTO foghorn.dvr_segments
			(artifact_hash, segment_name, sequence, media_start_ms, media_end_ms, duration_ms, s3_key, status)
			VALUES ($1, $2, $3, $4, $5, 6000, $6, 'pending')`, hash, name, i, int64(i)*6000, int64(i)*6000+6000, "dvr/"+name); err != nil {
			t.Fatal(err)
		}
	}

	marked, parentStatus, err := MarkDVRSegmentsUploaded(t.Context(), tenant, hash, "owner", []string{"c.ts", "a.ts"}, []int64{300, 100})
	if err != nil {
		t.Fatal(err)
	}
	if marked != 2 || parentStatus != "recording" {
		t.Fatalf("batch mark = %d rows on a %q recording, want 2 on recording", marked, parentStatus)
	}
	if again, _, err := MarkDVRSegmentsUploaded(t.Context(), tenant, hash, "owner", []string{"c.ts", "a.ts"}, []int64{300, 100}); err != nil || again != 0 {
		t.Fatalf("repeated batch mark = %d rows, %v; want 0", again, err)
	}
	rows, err := conn.QueryContext(t.Context(), `SELECT segment_name, status, COALESCE(size_bytes, -1) FROM foghorn.dvr_segments
		WHERE artifact_hash = $1 ORDER BY segment_name`, hash)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var name, status string
		var size int64
		if err := rows.Scan(&name, &status, &size); err != nil {
			t.Fatal(err)
		}
		got[name] = fmt.Sprintf("%s/%d", status, size)
	}
	want := map[string]string{"a.ts": "uploaded/100", "b.ts": "pending/-1", "c.ts": "uploaded/300"}
	for name, w := range want {
		if got[name] != w {
			t.Errorf("segment %s = %s, want %s", name, got[name], w)
		}
	}
	var location, sync string
	if err := conn.QueryRowContext(t.Context(), `SELECT storage_location, sync_status FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&location, &sync); err != nil {
		t.Fatal(err)
	}
	if location != "s3" || sync != "in_progress" {
		t.Fatalf("parent after the batch = %s/%s, want s3/in_progress", location, sync)
	}
}

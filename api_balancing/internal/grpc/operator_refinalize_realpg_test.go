//go:build schema_verify

package grpc

import (
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/google/uuid"
)

func TestOperatorRefinalizeRequiresStoredSourceAndUnclaimedReclaim_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,tenant_id,status,origin_type)
		VALUES ('recording','dvr',$1,'completed',NULL),('playback','vod',$1,'ready','dvr_chapter')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO foghorn.dvr_chapters(chapter_id,artifact_hash,mode,start_ms,end_ms,state,playback_artifact_hash,finalize_attempts,reclaim_started_at)
		VALUES ('good','recording','fixed_interval',0,1000,'frozen','playback',3,NULL),
		       ('reclaiming','recording','fixed_interval',0,1000,'frozen',NULL,3,NOW()),
		       ('no-source','recording','fixed_interval',1000,2000,'failed_source_missing',NULL,3,NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO foghorn.dvr_segments(artifact_hash,segment_name,sequence,media_start_ms,media_end_ms,duration_ms,size_bytes,s3_key,status)
		VALUES ('recording','stored',1,0,1000,1000,1234,'dvr/stored','uploaded')`); err != nil {
		t.Fatal(err)
	}
	q := foghorndb.New(db)
	for _, name := range []string{"reclaiming", "no-source", "good", "good"} {
		rows, err := q.RequeueDVRChapterFromStoredSource(t.Context(), foghorndb.RequeueDVRChapterFromStoredSourceParams{TenantID: tenant, ArtifactHash: "recording", ChapterID: name})
		if err != nil {
			t.Fatalf("requeue %s: %v", name, err)
		}
		if len(rows) > 0 && (name != "good" || rows[0].FinalizeAttempts != 3) {
			t.Fatalf("ineligible chapter %s was requeued: %v", name, rows)
		}
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM foghorn.artifacts WHERE artifact_hash='playback'`).Scan(&status); err != nil || status != "finalizing" {
		t.Fatalf("chapter playback status: %s, %v", status, err)
	}
}

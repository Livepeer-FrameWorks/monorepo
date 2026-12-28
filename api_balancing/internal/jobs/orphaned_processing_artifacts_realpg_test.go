//go:build schema_verify

package jobs

import (
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// A clip or VOD left in queued, requested or processing with no live processing job (never
// created, failed without settling the artifact, or purged) is failed with its public failure
// event, including rows that were stuck before the reconcile existed. An artifact with a live
// job and one inside the grace period are left alone.
func TestOrphanedProcessingArtifactsFail_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const tenant = "0e1a0000-0000-4000-8000-0000000000c1"
	artifact := func(hash, kind, status, age string) {
		t.Helper()
		if _, err := conn.Exec(`INSERT INTO foghorn.artifacts (artifact_hash, artifact_type, tenant_id, status, created_at, updated_at)
			VALUES ($1, $2, $3::uuid, $4, NOW() - $5::interval, NOW() - $5::interval)`, hash, kind, tenant, status, age); err != nil {
			t.Fatalf("seed artifact %s: %v", hash, err)
		}
	}
	job := func(hash, status string) {
		t.Helper()
		if _, err := conn.Exec(`INSERT INTO foghorn.processing_jobs (tenant_id, artifact_hash, job_type, status, created_at, updated_at)
			VALUES ($1::uuid, $2, 'process', $3, NOW() - INTERVAL '2 days', NOW() - INTERVAL '2 days')`, tenant, hash, status); err != nil {
			t.Fatalf("seed job %s: %v", hash, err)
		}
	}
	artifact("orphanclipnojob00000000000000001", "clip", "queued", "2 days")
	artifact("orphanclipfailedjob0000000000001", "clip", "processing", "2 days")
	job("orphanclipfailedjob0000000000001", "failed")
	artifact("orphanvodlegacy00000000000000001", "vod", "requested", "40 days")
	artifact("liveclipqueuedjob000000000000001", "clip", "queued", "2 days")
	job("liveclipqueuedjob000000000000001", "queued")
	artifact("youngclipnojob000000000000000001", "clip", "queued", "5 minutes")

	failed := NewOrphanedProcessingArtifactJob(OrphanedProcessingArtifactConfig{DB: conn, Logger: logging.NewLogger()}).reconcile()

	status := func(hash string) (string, string) {
		t.Helper()
		var s, msg string
		if err := conn.QueryRow(`SELECT status, COALESCE(error_message, '') FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&s, &msg); err != nil {
			t.Fatal(err)
		}
		return s, msg
	}
	for _, hash := range []string{"orphanclipnojob00000000000000001", "orphanclipfailedjob0000000000001", "orphanvodlegacy00000000000000001"} {
		if s, msg := status(hash); s != "failed" || msg != orphanedProcessingError {
			t.Fatalf("orphaned artifact %s = %q (%q), want failed with %q", hash, s, msg, orphanedProcessingError)
		}
	}
	if s, _ := status("liveclipqueuedjob000000000000001"); s != "queued" {
		t.Fatalf("clip with a queued job = %q, want queued", s)
	}
	if s, _ := status("youngclipnojob000000000000000001"); s != "queued" {
		t.Fatalf("clip inside the grace period = %q, want queued", s)
	}
	if failed != 3 {
		t.Fatalf("reconcile failed %d artifacts, want 3", failed)
	}
	events := func(eventType string) int {
		t.Helper()
		var n int
		if err := conn.QueryRow(`SELECT count(*) FROM foghorn.domain_event_outbox WHERE event_type = $1`, eventType).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if clips, uploads := events("clip.failed"), events("upload.failed"); clips != 2 || uploads != 1 {
		t.Fatalf("clip.failed=%d upload.failed=%d, want 2 and 1", clips, uploads)
	}
	if again := NewOrphanedProcessingArtifactJob(OrphanedProcessingArtifactConfig{DB: conn, Logger: logging.NewLogger()}).reconcile(); again != 0 {
		t.Fatalf("second pass failed %d artifacts, want 0", again)
	}
}

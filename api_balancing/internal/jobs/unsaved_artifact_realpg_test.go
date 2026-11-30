//go:build schema_verify

package jobs

import (
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// Only a finished clip or VOD that has never reached object storage counts, however old the others are,
// and a failed read reports nothing.
func TestOldestUnsavedArtifactAge_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	const tenant = "11111111-1111-1111-1111-111111111111"
	var readings []float64
	job := NewStaleFreezeCleanupJob(StaleFreezeCleanupConfig{
		DB: conn, Logger: logging.NewLogger(), StaleAfter: time.Hour,
		OldestUnsaved: func(seconds float64) { readings = append(readings, seconds) },
	})
	read := func() float64 {
		t.Helper()
		before := len(readings)
		job.reportOldestUnsaved()
		if len(readings) != before+1 {
			t.Fatalf("readings = %v, want one more", readings)
		}
		return readings[before]
	}
	insert := func(hash, kind, status, sync, activeKey string, pointer bool, hours int) {
		t.Helper()
		if _, err := conn.Exec(`INSERT INTO foghorn.artifacts
			(artifact_hash, artifact_type, tenant_id, status, sync_status, active_object_key, federated_pointer, created_at)
			VALUES ($1, $2, $3::uuid, $4, $5, NULLIF($6, ''), $7, NOW() - $8 * INTERVAL '1 hour')`,
			hash, kind, tenant, status, sync, activeKey, pointer, hours); err != nil {
			t.Fatalf("insert %s: %v", hash, err)
		}
	}

	insert("saved", "vod", "ready", "synced", "vod/saved", false, 500)
	insert("resaving", "vod", "ready", "failed", "vod/resaving", false, 400)
	insert("processing", "vod", "processing", "pending", "", false, 300)
	insert("deleted", "vod", "deleted", "failed", "", false, 300)
	insert("recording", "dvr", "ready", "pending", "", false, 300)
	insert("elsewhere", "vod", "ready", "pending", "", true, 300)
	if got := read(); got != 0 {
		t.Fatalf("age = %v with nothing unsaved, want 0", got)
	}

	insert("newer", "clip", "ready", "pending", "", false, 2)
	insert("oldest", "vod", "ready", "failed", "", false, 60)
	if got, want := read(), (60 * time.Hour).Seconds(); got < want || got > want+120 {
		t.Fatalf("age = %v, want the oldest unsaved recording's %v", got, want)
	}

	if _, err := conn.Exec(`UPDATE foghorn.artifacts SET sync_status = 'synced', active_object_key = 'vod/oldest' WHERE artifact_hash = 'oldest'`); err != nil {
		t.Fatal(err)
	}
	if got, want := read(), (2 * time.Hour).Seconds(); got < want || got > want+120 {
		t.Fatalf("age = %v after the oldest was saved, want %v", got, want)
	}

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	before := len(readings)
	job.reportOldestUnsaved()
	if len(readings) != before {
		t.Fatalf("a failed read reported %v", readings[before:])
	}
}

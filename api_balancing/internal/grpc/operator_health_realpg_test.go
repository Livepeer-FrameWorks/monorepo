//go:build schema_verify

package grpc

import (
	"testing"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestOperatorHealthReadsQueuesAndPressure_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	tenant := uuid.NewString()
	statements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO foghorn.artifact_event_outbox(event_kind,created_at,last_error)
		   VALUES ('vod_lifecycle', NOW()-INTERVAL '16 minutes','unavailable')`, nil},
		{`INSERT INTO foghorn.staging_cleanup_queue(object_key,last_error) VALUES ('retry-object','unavailable')`, nil},
		{`INSERT INTO foghorn.artifacts(artifact_hash, artifact_type, tenant_id) VALUES ('recording','dvr',$1)`, []any{tenant}},
		{`INSERT INTO foghorn.dvr_segments(artifact_hash,segment_name,sequence,media_start_ms,media_end_ms,duration_ms,size_bytes,s3_key,status,dropped_at)
		   VALUES ('recording','pending',1,0,1000,1000,1234,'dvr/pending','pending',NULL),
		          ('recording','lost',2,1000,2000,1000,567,'dvr/lost','lost_local',NOW())`, nil},
		{`INSERT INTO foghorn.dvr_chapters(chapter_id,artifact_hash,mode,start_ms,end_ms,state,last_finalize_ended_at)
		   VALUES ('failed-chapter','recording','fixed_interval',0,2000,'failed_permanent',NOW())`, nil},
		{`INSERT INTO foghorn.processing_jobs(tenant_id,job_type,status) VALUES ($1,'transcode','queued')`, []any{tenant}},
		{`INSERT INTO foghorn.node_components(node_id,component,current_version)
		   VALUES ('edge-a','mist','v0.3.40'), ('edge-a','helmsman','v0.3.18'), ('other-edge','mist','v0.3.53')`, nil},
		{`INSERT INTO foghorn.node_lifecycle(node_id,lifecycle,last_updated) VALUES
		   ('edge-a','{"delivery_health":{"trigger_wal_pending":7,"trigger_wal_oldest_seconds":120,"control_outbox_pending":12}}',NOW()),
		   ('edge-stale','{"delivery_health":{"trigger_wal_pending":99}}',NOW() - INTERVAL '1 hour'),
		   ('edge-unreported','{}',NOW())`, nil},
	}
	for _, row := range statements {
		if _, err := db.Exec(row.query, row.args...); err != nil {
			t.Fatal(err)
		}
	}
	s := &FoghornGRPCServer{db: db, logger: logging.NewLogger()}
	request := &foghornpb.DiagnoseOperationsRequest{WindowSeconds: 86400, Groups: []string{"outbox", "queues", "pressure", "transcode"}}
	if _, err := s.DiagnoseOperations(t.Context(), request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unauthenticated diagnostics: %v", err)
	}
	ctx := diagnoseCtx("jwt", "operator", true)
	snapshot, err := s.DiagnoseOperations(ctx, request)
	if err != nil || len(snapshot.GetUnavailable()) != 0 {
		t.Fatalf("snapshot: %v, %v", snapshot.GetUnavailable(), err)
	}
	values := make(map[string]float64)
	for _, signal := range snapshot.GetSignals() {
		values[signal.GetScope()+"/"+signal.GetName()] = signal.GetValue()
	}
	for name, want := range map[string]float64{
		"artifact_events/outbox_pending": 1, "artifact_events/outbox_pending_with_errors": 1, "domain_events/outbox_pending": 0,
		"staging_cleanup/cleanup_pending_with_errors": 1, "cell/dvr_unuploaded_bytes": 1234,
		"cell/dvr_lost_local_segments": 1, "dvr/chapter_failed_permanent": 1, "transcode/processing_pending": 1,
		"edge-a/edge_trigger_wal_pending": 7, "edge-a/edge_control_outbox_pending": 12, "edge-a/edge_trigger_wal_oldest_seconds": 120,
	} {
		if got, exists := values[name]; !exists || got != want {
			t.Errorf("%s = %v (exists %v), want %v", name, got, exists, want)
		}
	}
	if got := values["artifact_events/outbox_oldest_pending_seconds"]; got < 960 || got > 980 {
		t.Fatalf("outbox age = %.2f seconds", got)
	}
	if _, reported := values["edge-stale/edge_trigger_wal_pending"]; reported {
		t.Fatal("stale edge queue sample reported as current")
	}
	for _, signal := range snapshot.GetSignals() {
		if signal.GetScope() == "edge-unreported" && signal.Value != nil {
			t.Fatalf("unreported edge queue sample counted as measured: %v", signal)
		}
	}
	versions, err := reportedNodeVersions(ctx, foghorndb.New(db), []string{"edge-a", "unknown"})
	if err != nil || len(versions) != 2 || versions["edge-a"].GetMist() != "v0.3.40" ||
		versions["edge-a"].GetHelmsman() != "v0.3.18" || versions["unknown"].GetMist() != "" {
		t.Fatalf("reported versions: %v, %v", versions, err)
	}
}

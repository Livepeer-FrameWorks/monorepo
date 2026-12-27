//go:build schema_verify

package triggers

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/streamident"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

// The poller's vanish report says that one stream list lacked the stream. A Mist controller that
// has just restarted can answer such a list while every publisher is still connected, so the
// report must not end the publisher's session. The acknowledged absence report, which Helmsman
// sends only after the publisher stayed absent for its whole dwell, does end it.
func TestUnconfirmedAbsenceKeepsPublisherSession_RealPG(t *testing.T) {
	conn := startFoghornTriggersRealPG(t)
	control.SetDB(conn)
	t.Cleanup(func() { control.SetDB(nil) })
	installRegistryForTest(t)
	ctx := context.Background()
	const (
		internal = "restart-keeps-session"
		node     = "edge-a"
		pid      = int64(4242)
	)
	tenant, streamID, generation := uuid.NewString(), uuid.NewString(), uuid.NewString()
	runtimeName, err := streamident.BoundRuntimeName(internal, streamident.RuntimePublisher, generation)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err = conn.ExecContext(ctx, `
		INSERT INTO foghorn.ingest_sessions
			(id, tenant_id, node_id, stream_internal_name, connector_pid, start_trigger_uuid, started_at_unix_millis,
			 projection_state, source_revision, runtime_layout_version, runtime_name, publisher_lease_epoch)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, 'start', $6, 'active', 1, 1, $7, 1)`,
		generation, tenant, node, internal, pid, now.Add(-time.Hour).UnixMilli(), runtimeName); err != nil {
		t.Fatalf("seed publisher session: %v", err)
	}
	endedReason := func() string {
		t.Helper()
		var reason sql.NullString
		if scanErr := conn.QueryRowContext(ctx, `SELECT CASE WHEN ended_at IS NULL THEN NULL ELSE ended_reason END
			FROM foghorn.ingest_sessions WHERE id = $1::uuid AND tenant_id = $2::uuid`, generation, tenant).Scan(&reason); scanErr != nil {
			t.Fatalf("read publisher session: %v", scanErr)
		}
		return reason.String
	}
	lifecycle := func() *ipcpb.StreamLifecycleUpdate {
		return &ipcpb.StreamLifecycleUpdate{
			NodeId: node, TenantId: &tenant, StreamId: &streamID, InternalName: internal, Status: "offline",
			ProcessObservation: &ipcpb.MistStreamProcessObservation{RuntimeName: runtimeName},
		}
	}
	p := NewProcessor(logging.NewLogger(), nil, nil, nil, nil)

	if _, _, err = p.ProcessTypedTrigger(&ipcpb.MistTrigger{
		TriggerType: "STREAM_LIFECYCLE_UPDATE", NodeId: node, TenantId: &tenant, StreamId: &streamID,
		Timestamp: now.Unix(), TriggerUnixMillis: now.UnixMilli(),
		TriggerPayload: &ipcpb.MistTrigger_StreamLifecycleUpdate{StreamLifecycleUpdate: lifecycle()},
	}); err != nil {
		t.Fatalf("vanish report: %v", err)
	}
	if reason := endedReason(); reason != "" {
		t.Fatalf("one stream list without the stream ended a connected publisher's session as %q", reason)
	}

	if _, _, err = p.ProcessTypedTrigger(&ipcpb.MistTrigger{
		TriggerType: "INGEST_RUNTIME_ABSENT", NodeId: node, TenantId: &tenant, StreamId: &streamID, Blocking: true,
		RequestId: uuid.NewString(), Timestamp: now.Unix(), TriggerUnixMillis: now.UnixMilli(), ClusterId: proto.String("cluster-A"),
		TriggerPayload: &ipcpb.MistTrigger_IngestRuntimeAbsent{IngestRuntimeAbsent: &ipcpb.IngestRuntimeAbsent{
			Lifecycle: lifecycle(), IngestGeneration: generation, IngestConnectorPid: pid,
		}},
	}); err != nil {
		t.Fatalf("confirmed absence report: %v", err)
	}
	if reason := endedReason(); reason != "runtime_absent" {
		t.Fatalf("confirmed absence left the session's end as %q, want runtime_absent", reason)
	}
}

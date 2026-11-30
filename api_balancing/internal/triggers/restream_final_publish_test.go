package triggers

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/pushstatusoutbox"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

// The final report is the restream's usage record. It is published whatever happens to the status update,
// and the status update happens whether or not it can be published. Either failure keeps the event.
func TestFinalRestreamReportAndStatusDoNotDependOnEachOther(t *testing.T) {
	statusErr := errors.New("status refused")
	for _, tc := range []struct {
		name               string
		statusErr          error
		publishes          bool
		wantErr, wantEvent bool
	}{
		{name: "both succeed", publishes: true, wantEvent: true},
		{name: "the status is refused", statusErr: statusErr, publishes: true, wantErr: true, wantEvent: true},
		{name: "the event cannot be published", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			previousDB := control.GetDB()
			control.SetDB(db)
			t.Cleanup(func() { control.SetDB(previousDB) })
			const (
				streamName = "live+final-publish"
				tenantID   = "61111111-1111-4111-8111-111111111111"
				streamID   = "62222222-2222-4222-8222-222222222222"
				targetID   = "63333333-3333-4333-8333-333333333333"
				generation = "64444444-4444-4444-8444-444444444444"
			)
			untrackPushTargets(streamName)
			t.Cleanup(func() { untrackPushTargets(streamName) })
			trackPushTargetsForGeneration(streamName, tenantID, streamID, generation, 7, "node-a", 0,
				[]*commodorepb.PushTargetInternal{{Id: targetID, TargetUri: "rtmp://example.test/live/key"}})
			insert := mock.ExpectExec(regexp.QuoteMeta("INSERT INTO foghorn.push_target_status_outbox")).
				WithArgs(targetID, tenantID, "idle", pushstatusoutbox.ReasonStopped, sqlmock.AnyArg(), sqlmock.AnyArg())
			if tc.statusErr != nil {
				insert.WillReturnError(tc.statusErr)
			} else {
				insert.WillReturnResult(sqlmock.NewResult(1, 1))
			}

			capture, client := startDecklogCapture(t)
			p := newTestProcessor(t)
			p.decklogClient = client
			if !tc.publishes {
				var none *decklog.BatchedClient
				p.decklogClient = none
			}
			_, _, err = p.handleRestreamStatus(&ipcpb.MistTrigger{
				NodeId: "node-a", TriggerType: "RESTREAM_STATUS_FINAL", TenantId: proto.String(tenantID),
				TriggerPayload: &ipcpb.MistTrigger_RestreamStatus{RestreamStatus: &ipcpb.PushTargetStatusReport{
					TargetId: targetID, TenantId: tenantID, StreamId: streamID, StreamName: streamName,
					SourceGeneration: generation, TargetRevision: 7,
					State: ipcpb.RestreamState_RESTREAM_STATE_IDLE, Reason: ipcpb.RestreamReason_RESTREAM_REASON_STOPPED,
					SourceEventId: "final-publish", StartedAtMs: time.Now().Add(-time.Minute).UnixMilli(), EndedAtMs: time.Now().UnixMilli(),
				}},
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, want one: %t", err, tc.wantErr)
			}
			if tc.statusErr != nil && !strings.Contains(err.Error(), tc.statusErr.Error()) {
				t.Errorf("error %v does not name the refused status", err)
			}
			if got := len(capture.received()); (got == 1) != tc.wantEvent {
				t.Errorf("published %d final reports, want one: %t", got, tc.wantEvent)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("the status was not attempted: %v", err)
			}
		})
	}
}

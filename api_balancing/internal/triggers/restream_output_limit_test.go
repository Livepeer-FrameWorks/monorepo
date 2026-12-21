package triggers

import (
	"context"
	"fmt"
	"regexp"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/pushstatusoutbox"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/resourcelimits"
	"google.golang.org/protobuf/proto"
)

// A stream whose stored destinations predate the limit activates the first
// ones by ID, with and without a viewer limit, and marks the others failed.
func TestActivationBoundsRestreamOutputsPerStream(t *testing.T) {
	const (
		tenantID   = "11111111-1111-4111-8111-111111111111"
		generation = "33333333-3333-4333-8333-333333333333"
		attempt    = "44444444-4444-4444-8444-444444444444"
		limit      = resourcelimits.RestreamTargetsPerStream
	)
	for _, tc := range []struct {
		name       string
		stored     int
		maxViewers int32
	}{
		{"unlimited_viewers", limit + 5, 0},
		{"viewer_limit", limit + 5, 500},
		{"at_the_limit", limit, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capacity := state.ResetDefaultTenantCapacityForTests()
			t.Cleanup(func() { state.ResetDefaultTenantCapacityForTests() })
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			previousDB := control.GetDB()
			control.SetDB(db)
			t.Cleanup(func() { control.SetDB(previousDB) })
			if configErr := control.ConfigureAdmissionEffectEncryption("restream-output-limit-test-key"); configErr != nil {
				t.Fatal(configErr)
			}

			streamName := "live+output-limit-" + tc.name
			activation := &ipcpb.ActivatePushTargets{
				StreamName: streamName, TenantId: tenantID, SourceGeneration: generation,
				TargetRevision: 7, ActivationAttempt: attempt, MaxViewers: tc.maxViewers,
			}
			id := func(i int) string { return fmt.Sprintf("55555555-5555-4555-8555-%012d", i) }
			// Stored order is not ID order.
			for i := tc.stored - 1; i >= 0; i-- {
				activation.Targets = append(activation.Targets, &ipcpb.PushTargetSpec{
					TargetId: id(i), TargetUri: fmt.Sprintf("rtmp://example.test/live/%d", i),
				})
			}
			untrackPushTargets(streamName)
			t.Cleanup(func() { untrackPushTargets(streamName) })
			effect := control.AdmissionEffect{
				TenantID: tenantID, InternalName: "output-limit", NodeID: "node-a", SourceGeneration: generation,
				DrainDone: true, BroadcastDone: true, DecklogDone: true,
			}
			if effect.PushTargets, err = proto.Marshal(activation); err != nil {
				t.Fatal(err)
			}
			for i := limit; i < tc.stored; i++ {
				mock.ExpectExec(regexp.QuoteMeta("INSERT INTO foghorn.push_target_status_outbox")).
					WithArgs(id(i), tenantID, "failed", pushstatusoutbox.ReasonCapacityExhausted,
						"this stream already has 20 active restream destinations", sqlmock.AnyArg()).
					WillReturnResult(sqlmock.NewResult(1, 1))
			}
			mock.ExpectExec(regexp.QuoteMeta("UPDATE foghorn.admission_push_target_revisions")).
				WillReturnResult(sqlmock.NewResult(0, 1))

			p := newTestProcessor(t)
			p.nodeOwnedLocally = func(string) bool { return true }
			p.restreamAttemptSupport = func(string) error { return nil }
			p.restreamTrackPolicySupport = func(string, *ipcpb.ActivatePushTargets) error { return nil }
			var dispatched *ipcpb.ActivatePushTargets
			p.sendActivateLocal = func(_ context.Context, _ string, req *ipcpb.ActivatePushTargets) error {
				dispatched = proto.CloneOf(req)
				return nil
			}
			legs, err := p.ApplyAdmissionEffect(context.Background(), effect)
			if err != nil {
				t.Fatal(err)
			}
			if len(dispatched.GetTargets()) != limit {
				t.Fatalf("activated %d restream outputs, want %d", len(dispatched.GetTargets()), limit)
			}
			for i, target := range dispatched.GetTargets() {
				if tc.stored > limit && target.GetTargetId() != id(i) {
					t.Fatalf("output %d is %s, want %s", i, target.GetTargetId(), id(i))
				}
			}
			if legs.CapacityPending == nil || *legs.CapacityPending {
				t.Fatal("destinations over the stream limit must not be retried as pending viewer capacity")
			}
			wantReserved := 0
			if tc.maxViewers > 0 {
				wantReserved = limit
			}
			if got := capacity.CountViewers(tenantID); got != wantReserved {
				t.Fatalf("reserved viewer capacity = %d, want %d", got, wantReserved)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

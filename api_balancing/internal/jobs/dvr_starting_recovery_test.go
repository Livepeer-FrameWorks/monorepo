package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/DATA-DOG/go-sqlmock"
)

// dvrRecoverySeams captures the worker's control-plane calls so the deadline/dispatch logic can be
// exercised without a live gRPC control plane.
type dvrRecoverySeams struct {
	mu               sync.Mutex
	startCalls       int
	stopCalls        int
	registerCalls    int
	finalizeCalls    int
	finalizeReason   string
	finalizeRetained bool
	startErr         error
	stopErr          error
	registerErr      error
	finalizeOpts     control.FinalizeOptions
	pendingSegments  bool
	pendingChecks    int
}

func (s *dvrRecoverySeams) wire(j *DVRStartingRecoveryJob) {
	j.sendStart = func(string, *ipcpb.DVRStartRequest) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.startCalls++
		return s.startErr
	}
	j.sendStop = func(string, *ipcpb.DVRStopRequest) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.stopCalls++
		return s.stopErr
	}
	j.registerOrigin = func(context.Context, string, string, string) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.registerCalls++
		return s.registerErr
	}
	j.finalizeDVR = func(_ context.Context, _ string, opts control.FinalizeOptions) (control.FinalizeResult, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.finalizeCalls++
		s.finalizeReason = opts.ReportedError
		s.finalizeRetained = opts.RetainStopObligation
		s.finalizeOpts = opts
		return control.FinalizeResult{ArtifactStatus: "failed"}, nil
	}
	j.pendingSegments = func(context.Context, string) (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pendingChecks++
		return s.pendingSegments, nil
	}
}

func newDVRRecoveryJob(t *testing.T) (*DVRStartingRecoveryJob, sqlmock.Sqlmock, func()) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	j := NewDVRStartingRecoveryJob(DVRStartingRecoveryConfig{DB: db, Logger: logging.NewLogger()})
	return j, mock, func() { _ = db.Close() }
}

func dvrRecoveryScanRow(status, state string, dispatchedAt int64) *sqlmock.Rows {
	d, _ := json.Marshal(DVRStartDispatch{
		State:             state,
		NodeID:            "node-1",
		NodeBaseURL:       "http://node-1",
		SourceRuntimeName: "live+stream1",
		SourceBaseURL:     "dtsc://node-1/live+stream1",
		SegmentSeconds:    6,
		WindowSeconds:     120,
		MaxEntries:        20,
		StreamID:          "stream-uuid",
		InternalName:      "stream1",
		DispatchedAt:      dispatchedAt,
	})
	return sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "status", "dvr_start_dispatch"}).
		AddRow("dvr-1", "t1", status, string(d))
}

// (a) A 'pending' row past the hard grace with no node progress surfaces 'failed' to the USER but does
// NOT abandon a possibly-running recording: it persists a durable stop obligation BEFORE sending a
// best-effort compensating stop, finalizes with the obligation RETAINED (so the row stays in the drain
// scan), and never re-dispatches start. The deadline is evaluated independently of send success.
func TestDVRStartingRecovery_PastDeadlineSurfacesFailedAndRetainsStopObligation(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{startErr: nil}
	seams.wire(j)

	pastDispatch := time.Now().Add(-30 * time.Minute).Unix() // > 15m default failAfter
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRow("starting", DVRDispatchStatePending, pastDispatch))
	// The stop obligation is persisted (durable-before-send) before the compensating stop is dispatched.
	mock.ExpectExec(`UPDATE foghorn\.artifacts`).WillReturnResult(sqlmock.NewResult(0, 1))

	j.reconcile()

	if seams.finalizeCalls != 1 {
		t.Fatalf("expected exactly one finalize, got %d", seams.finalizeCalls)
	}
	if !seams.finalizeRetained {
		t.Fatalf("expected finalize to RETAIN the stop obligation at the hard grace")
	}
	if seams.startCalls != 0 {
		t.Fatalf("expected NO start re-dispatch past the hard deadline, got %d", seams.startCalls)
	}
	if seams.stopCalls != 1 {
		t.Fatalf("expected one best-effort compensating stop, got %d", seams.stopCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// (a2) Stop-send-SUCCEEDS-but-ack-lost: a 'stop_pending' row still reconciles to STOP — the recovery
// worker re-sends the compensating stop and never re-dispatches start, because a successful send is not
// an acknowledgement (only the node's DVRStopped is). No finalize is driven by the worker.
func TestDVRStartingRecovery_StopPendingAckLostResendsStopNeverStarts(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{stopErr: nil} // send succeeds, but ack is (modeled as) lost
	seams.wire(j)

	// Even PAST the hard grace, a stop_pending row drains stop — it is NOT finalized-and-removed.
	pastDispatch := time.Now().Add(-30 * time.Minute).Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRow("failed", DVRDispatchStateStopPending, pastDispatch))

	j.reconcile()

	if seams.stopCalls != 1 {
		t.Fatalf("expected one stop re-send on ack-lost, got %d", seams.stopCalls)
	}
	if seams.startCalls != 0 {
		t.Fatalf("expected NO start re-dispatch for a stop_pending row, got %d", seams.startCalls)
	}
	if seams.finalizeCalls != 0 {
		t.Fatalf("expected the worker to NOT finalize a stop_pending row (node DVRStopped does), got %d", seams.finalizeCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// (b) A 'starting'/pending row WITHIN the deadline re-registers the origin and re-dispatches the start;
// it is not finalized.
func TestDVRStartingRecovery_WithinDeadlineRedispatches(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	recentDispatch := time.Now().Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRow("starting", DVRDispatchStatePending, recentDispatch))

	j.reconcile()

	if seams.registerCalls != 1 || seams.startCalls != 1 {
		t.Fatalf("expected origin re-register + start re-dispatch, got register=%d start=%d", seams.registerCalls, seams.startCalls)
	}
	if seams.finalizeCalls != 0 {
		t.Fatalf("expected no finalize within the deadline, got %d", seams.finalizeCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// (c) A 'stop_pending' row within the deadline re-sends the compensating stop and is not finalized.
func TestDVRStartingRecovery_StopPendingResendsStop(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	recentDispatch := time.Now().Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRow("recording", DVRDispatchStateStopPending, recentDispatch))
	mock.ExpectExec(`stop_pending_since`).WithArgs("dvr-1", "t1").WillReturnResult(sqlmock.NewResult(0, 1))

	j.reconcile()

	if seams.stopCalls != 1 {
		t.Fatalf("expected one stop re-send, got %d", seams.stopCalls)
	}
	if seams.startCalls != 0 || seams.finalizeCalls != 0 {
		t.Fatalf("expected no start/finalize on stop_pending, got start=%d finalize=%d", seams.startCalls, seams.finalizeCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func dvrStopPendingScanRow(status string, stopPendingSince int64) *sqlmock.Rows {
	d, _ := json.Marshal(DVRStartDispatch{
		State:             DVRDispatchStateStopPending,
		NodeID:            "node-1",
		SourceRuntimeName: "live+stream1",
		DispatchedAt:      time.Now().Add(-240 * time.Hour).Unix(),
		StopPendingSince:  stopPendingSince,
	})
	return sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "status", "dvr_start_dispatch"}).
		AddRow("dvr-1", "t1", status, string(d))
}

// A recording whose node never acknowledges the stop (the node is gone, or keeps answering with a
// report the writer fence rejects) must not stay 'stopping' forever with no retention. Once the
// obligation is older than the acknowledgement grace and the ledger holds no unstored segment, the
// drain settles the recording from the ledger as a control-plane caller and keeps the stop
// obligation, so the node's eventual DVRStopped still releases it.
func TestDVRStartingRecovery_UnacknowledgedStopSettlesFromLedger(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	since := time.Now().Add(-j.stopAckGrace - time.Minute).Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrStopPendingScanRow("stopping", since))
	mock.ExpectExec(`SET ended_at`).WithArgs("dvr-1", "t1").WillReturnResult(sqlmock.NewResult(0, 1))

	j.reconcile()

	if seams.stopCalls != 1 {
		t.Fatalf("expected the stop to be re-sent before settling, got %d", seams.stopCalls)
	}
	if seams.finalizeCalls != 1 {
		t.Fatalf("expected the unacknowledged stop to settle the recording from the ledger, got %d finalize calls", seams.finalizeCalls)
	}
	if !seams.finalizeOpts.RetainStopObligation {
		t.Fatalf("expected the ledger settle to keep the stop obligation for the node's acknowledgement")
	}
	if seams.finalizeOpts.ReportingNodeID != "" {
		t.Fatalf("expected a control-plane finalize with no reporting node, got %q", seams.finalizeOpts.ReportingNodeID)
	}
	if seams.finalizeOpts.StorageNodeID != "node-1" {
		t.Fatalf("expected the recording node as storage node, got %q", seams.finalizeOpts.StorageNodeID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// The acknowledgement grace counts from the first time the drain saw the obligation: an obligation
// without a stamp gets one and is not settled in that pass, and one inside the grace is left alone.
func TestDVRStartingRecovery_StopObligationWithinAckGraceIsNotSettled(t *testing.T) {
	for name, since := range map[string]int64{
		"unstamped":    0,
		"within grace": time.Now().Add(-5 * time.Minute).Unix(),
	} {
		t.Run(name, func(t *testing.T) {
			j, mock, cleanup := newDVRRecoveryJob(t)
			defer cleanup()
			seams := &dvrRecoverySeams{}
			seams.wire(j)

			mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrStopPendingScanRow("stopping", since))
			if since == 0 {
				mock.ExpectExec(`stop_pending_since`).WithArgs("dvr-1", "t1").WillReturnResult(sqlmock.NewResult(0, 1))
			}

			j.reconcile()

			if seams.stopCalls != 1 || seams.finalizeCalls != 0 {
				t.Fatalf("expected a stop re-send and no settle, got stop=%d finalize=%d", seams.stopCalls, seams.finalizeCalls)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// Segments the ledger has not stored hold the settle back past the acknowledgement grace, because
// a live node may still upload them; past the hard bound the recording settles anyway and the
// finalizer classifies what never arrived as lost.
func TestDVRStartingRecovery_UnstoredSegmentsDelaySettleUntilHardBound(t *testing.T) {
	for name, tc := range map[string]struct {
		age      func(j *DVRStartingRecoveryJob) time.Duration
		finalize int
	}{
		"past ack grace":  {age: func(j *DVRStartingRecoveryJob) time.Duration { return j.stopAckGrace + time.Minute }, finalize: 0},
		"past hard bound": {age: func(j *DVRStartingRecoveryJob) time.Duration { return j.stopSettleHardBound + time.Minute }, finalize: 1},
	} {
		t.Run(name, func(t *testing.T) {
			j, mock, cleanup := newDVRRecoveryJob(t)
			defer cleanup()
			seams := &dvrRecoverySeams{pendingSegments: true}
			seams.wire(j)

			mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrStopPendingScanRow("stopping", time.Now().Add(-tc.age(j)).Unix()))
			if tc.finalize > 0 {
				mock.ExpectExec(`SET ended_at`).WithArgs("dvr-1", "t1").WillReturnResult(sqlmock.NewResult(0, 1))
			}

			j.reconcile()

			if seams.finalizeCalls != tc.finalize {
				t.Fatalf("expected %d finalize calls, got %d", tc.finalize, seams.finalizeCalls)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("unmet SQL expectations: %v", err)
			}
		})
	}
}

// A recording that is already terminal only drains its retained stop obligation; the drain never
// finalizes it again, however old the obligation is. A stop hint (no scanned status) never settles.
func TestDVRStartingRecovery_TerminalOrHintedStopIsNeverSettled(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	old := time.Now().Add(-48 * time.Hour).Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrStopPendingScanRow("completed", old))
	j.reconcile()
	j.reconcileOne(context.Background(), startingDVRRow{artifactHash: "dvr-2", tenantID: "t1",
		dispatch: DVRStartDispatch{State: DVRDispatchStateStopPending, NodeID: "node-1", StopPendingSince: old}})

	if seams.stopCalls != 2 || seams.finalizeCalls != 0 {
		t.Fatalf("expected two stop re-sends and no settle, got stop=%d finalize=%d", seams.stopCalls, seams.finalizeCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// (d) A 'requested' row carrying a descriptor (crash between the insert and the 'starting' transition)
// is resumed: origin re-registered + start re-dispatched, exactly like a 'starting'/pending row.
func TestDVRStartingRecovery_RequestedWithDescriptorResumed(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	recentDispatch := time.Now().Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRow("requested", DVRDispatchStatePending, recentDispatch))

	j.reconcile()

	if seams.registerCalls != 1 || seams.startCalls != 1 {
		t.Fatalf("expected requested row to be resumed (register+start), got register=%d start=%d", seams.registerCalls, seams.startCalls)
	}
	if seams.finalizeCalls != 0 {
		t.Fatalf("expected no finalize for a fresh requested row, got %d", seams.finalizeCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// dvrRecoveryScanRowWithGen is dvrRecoveryScanRow plus a bound ingest generation, for the
// start-redelivery supersession fence.
func dvrRecoveryScanRowWithGen(status, state string, dispatchedAt int64, ingestGen string) *sqlmock.Rows {
	d, _ := json.Marshal(DVRStartDispatch{
		State:             state,
		NodeID:            "node-1",
		NodeBaseURL:       "http://node-1",
		SourceRuntimeName: "live+stream1",
		SourceBaseURL:     "dtsc://node-1/live+stream1",
		IngestGeneration:  ingestGen,
		SegmentSeconds:    6,
		WindowSeconds:     120,
		MaxEntries:        20,
		StreamID:          "stream-uuid",
		InternalName:      "stream1",
		DispatchedAt:      dispatchedAt,
	})
	return sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "status", "dvr_start_dispatch"}).
		AddRow("dvr-1", "t1", status, string(d))
}

// B2 restart-safety: a stranded 'pending' start WITHIN the deadline whose ingest generation
// has already ended (the publisher's PUSH_INPUT_CLOSE landed) must NOT be re-dispatched —
// the durable ended-generation state, not the lost in-memory tombstone, supersedes it. It is
// converted to a durable stop obligation and a compensating stop is sent instead.
func TestDVRStartingRecovery_EndedIngestGenerationSupersedesRedispatch(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	recentDispatch := time.Now().Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRowWithGen("starting", DVRDispatchStatePending, recentDispatch, "gen-x"))
	// The generation is looked up and found ENDED.
	mock.ExpectQuery(`SELECT \(ended_at IS NOT NULL\)::boolean AS ended FROM foghorn\.ingest_sessions`).
		WithArgs("gen-x", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"ended"}).AddRow(true))
	// The stop obligation is persisted durable-before-send.
	mock.ExpectExec(`UPDATE foghorn\.artifacts`).WillReturnResult(sqlmock.NewResult(0, 1))

	j.reconcile()

	if seams.startCalls != 0 {
		t.Fatalf("an ended ingest generation must NOT re-dispatch start, got %d", seams.startCalls)
	}
	if seams.registerCalls != 0 {
		t.Fatalf("a superseded start must not re-register origin, got %d", seams.registerCalls)
	}
	if seams.stopCalls != 1 {
		t.Fatalf("expected one compensating stop for the ended generation, got %d", seams.stopCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// A stranded 'pending' start whose ingest generation is still ACTIVE re-dispatches normally:
// the fence only suppresses a provably-superseded start.
func TestDVRStartingRecovery_ActiveIngestGenerationStillRedispatches(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	seams := &dvrRecoverySeams{}
	seams.wire(j)

	recentDispatch := time.Now().Unix()
	mock.ExpectQuery(`FROM foghorn\.artifacts a`).WillReturnRows(dvrRecoveryScanRowWithGen("starting", DVRDispatchStatePending, recentDispatch, "gen-live"))
	mock.ExpectQuery(`SELECT \(ended_at IS NOT NULL\)::boolean AS ended FROM foghorn\.ingest_sessions`).
		WithArgs("gen-live", "t1").
		WillReturnRows(sqlmock.NewRows([]string{"ended"}).AddRow(false))

	j.reconcile()

	if seams.registerCalls != 1 || seams.startCalls != 1 {
		t.Fatalf("an active generation must re-dispatch, got register=%d start=%d", seams.registerCalls, seams.startCalls)
	}
	if seams.stopCalls != 0 {
		t.Fatalf("an active generation must not send a stop, got %d", seams.stopCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

// A freshly committed stop must wake the existing worker immediately, without
// making admission wait for storage-node network I/O.
func TestDVRStartingRecovery_StopHintWakesWithoutBlockingAdmission(t *testing.T) {
	j := NewDVRStartingRecoveryJob(DVRStartingRecoveryConfig{Logger: logging.NewLogger(), Interval: time.Hour})
	entered, release := make(chan *ipcpb.DVRStopRequest, 1), make(chan struct{})
	j.sendStop = func(node string, request *ipcpb.DVRStopRequest) error {
		if node != "storage-hint" {
			t.Errorf("node=%q", node)
		}
		entered <- request
		<-release
		return nil
	}
	j.Start()
	defer j.Stop()
	defer close(release)
	returned := make(chan struct{})
	go func() {
		control.QueueDVRStopClaims("5eed517e-ba5e-da7a-517e-ba5eda7a0001", []control.DVRStopClaim{{DVRHash: "fresh-stop-hint", StorageNodeID: "storage-hint"}})
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("admission waited for storage stop I/O")
	}
	select {
	case request := <-entered:
		if request.GetDvrHash() != "fresh-stop-hint" || request.GetCommandGeneration() != control.DVRStopCommandGeneration {
			t.Fatalf("stop=%+v", request)
		}
	case <-time.After(time.Second):
		t.Fatal("fresh durable stop did not wake recovery worker")
	}
}

func TestDVRStartingRecovery_GenerationHintDrainsFreshStops(t *testing.T) {
	j, mock, cleanup := newDVRRecoveryJob(t)
	defer cleanup()
	mock.ExpectQuery("ListDVRStopClaimsByGeneration").WithArgs("tenant-stop", "generation-stop").WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "storage_node_id"}).AddRow("dvr-generation-stop", "storage-generation"))
	called := false
	j.sendStop = func(node string, request *ipcpb.DVRStopRequest) error {
		called = true
		if node != "storage-generation" || request.GetDvrHash() != "dvr-generation-stop" {
			t.Fatalf("stop %q %+v", node, request)
		}
		return nil
	}
	j.dispatchStopHint(control.DVRStopDispatchHint{TenantID: "tenant-stop", Generation: "generation-stop"})
	if !called {
		t.Fatal("fresh settlement stop was not drained")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A recording's committed stop is sent while the periodic scan and other stops are held up by nodes that do not answer.
func TestDVRStartingRecovery_StopsAreSentBesideASlowScan(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery("ListStaleDVRStartObligations").WillReturnRows(sqlmock.NewRows([]string{"artifact_hash", "tenant_id", "status", "dvr_start_dispatch"}).
		AddRow("scanned", "tenant-stop", "failed", `{"state":"stop_pending","node_id":"silent-scan"}`))
	j := NewDVRStartingRecoveryJob(DVRStartingRecoveryConfig{DB: db, Logger: logging.NewLogger(), Interval: time.Hour})
	const stops = 200
	scanning, release := make(chan struct{}), make(chan struct{})
	sent := make(chan string, stops)
	j.sendStop = func(node string, request *ipcpb.DVRStopRequest) error {
		switch node {
		case "silent-scan":
			close(scanning)
			<-release
		case "silent-hint":
			<-release
		default:
			sent <- request.GetDvrHash()
		}
		return nil
	}
	j.Start()
	defer j.Stop()
	defer close(release)
	<-scanning
	control.QueueDVRStopClaims("5eed517e-ba5e-da7a-517e-ba5eda7a0001", []control.DVRStopClaim{{DVRHash: "held", StorageNodeID: "silent-hint"}})
	for i := range stops {
		control.QueueDVRStopClaims("5eed517e-ba5e-da7a-517e-ba5eda7a0001", []control.DVRStopClaim{{DVRHash: fmt.Sprintf("stop-%d", i), StorageNodeID: "storage-hint"}})
	}
	deadline := time.After(5 * time.Second)
	for i := range stops {
		select {
		case <-sent:
		case <-deadline:
			t.Fatalf("%d of %d committed stops were sent while the scan waited for a node", i, stops)
		}
	}
}

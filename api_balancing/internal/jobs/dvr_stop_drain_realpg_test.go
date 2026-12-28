//go:build schema_verify

package jobs

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

const dvrStopDrainTenant = "00000000-0000-4000-8000-0000000000e2"

// The drain read its batch ORDER BY updated_at LIMIT 50, and re-sending a stop never moved a row, so
// the 50 oldest open obligations were re-sent on every pass and every other obligation, including a
// newly created one, was never reached. A new obligation is now drained on the next pass and every
// due obligation is reached in turn.
func TestDVRStopDrainReachesEveryObligationPastOldOnes_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx := t.Context()
	clock := time.Now()

	// 1,000 recordings settled long ago whose nodes never acknowledged the stop, every one due.
	if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch, updated_at)
		SELECT 'old-' || lpad(i::text, 4, '0'), 'dvr', $1, 'completed', 'live-stream',
		       jsonb_build_object('state', 'stop_pending', 'node_id', 'edge-old',
		                          'stop_pending_since', $2::bigint - 864000,
		                          'stop_resend_attempts', 6,
		                          'stop_next_attempt_at', $2::bigint - 60),
		       NOW() - INTERVAL '10 days'
		FROM generate_series(1, 1000) AS i`, dvrStopDrainTenant, clock.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch, updated_at)
		VALUES ('new-obligation', 'dvr', $1, 'stopping', 'live-stream',
		        jsonb_build_object('state', 'stop_pending', 'node_id', 'edge-new'),
		        NOW() - INTERVAL '3 minutes')`, dvrStopDrainTenant); err != nil {
		t.Fatal(err)
	}

	var sendsMu sync.Mutex // one pass sends several stops at once
	sends := map[string]int{}
	j := NewDVRStartingRecoveryJob(DVRStartingRecoveryConfig{DB: conn, Logger: logging.NewLogger()})
	j.now = func() time.Time { return clock }
	j.sendStop = func(_ string, req *ipcpb.DVRStopRequest) error {
		sendsMu.Lock()
		defer sendsMu.Unlock()
		sends[req.GetDvrHash()]++
		return control.ErrNotConnected
	}

	j.reconcile()
	if sends["new-obligation"] != 1 {
		t.Fatalf("first pass with 1,000 older obligations: new obligation sent %d times, want 1", sends["new-obligation"])
	}

	for pass := 2; pass <= 21; pass++ {
		clock = clock.Add(time.Minute)
		j.reconcile()
	}
	for i := 1; i <= 1000; i++ {
		hash := fmt.Sprintf("old-%04d", i)
		if sends[hash] != 1 {
			t.Fatalf("after 21 passes %s was sent %d times, want exactly 1 (every due obligation reached once, then backed off)", hash, sends[hash])
		}
	}
}

// A recording settled from the ledger keeps its stop obligation until its node acknowledges, and the
// drain re-sent that stop every minute for as long as the node stayed silent. The re-sends of a
// terminal recording now back off from one minute, doubling to one hour, and the schedule is kept
// in the row so a restarted Foghorn continues it instead of starting over.
func TestDVRStopResendBacksOffForTerminalRecording_RealPG(t *testing.T) {
	conn := startRealPGForCleanup(t)
	ctx := t.Context()
	start := time.Now()
	clock := start

	if _, err := conn.ExecContext(ctx, `INSERT INTO foghorn.artifacts
		(artifact_hash, artifact_type, tenant_id, status, stream_internal_name, dvr_start_dispatch, updated_at)
		VALUES ('settled-dec-1', 'dvr', $1, 'completed', 'live-stream',
		        jsonb_build_object('state', 'stop_pending', 'node_id', 'edge-us-1',
		                           'stop_pending_since', $2::bigint - 7200),
		        NOW() - INTERVAL '10 minutes')`, dvrStopDrainTenant, start.Unix()); err != nil {
		t.Fatal(err)
	}

	var sentAt []int
	newJob := func() *DVRStartingRecoveryJob {
		j := NewDVRStartingRecoveryJob(DVRStartingRecoveryConfig{DB: conn, Logger: logging.NewLogger()})
		j.now = func() time.Time { return clock }
		j.sendStop = func(string, *ipcpb.DVRStopRequest) error {
			sentAt = append(sentAt, int(clock.Sub(start)/time.Minute))
			return nil
		}
		return j
	}
	j := newJob()
	for minute := 0; minute <= 360; minute++ {
		clock = start.Add(time.Duration(minute) * time.Minute)
		if minute == 100 {
			// A Foghorn restart keeps the schedule.
			j = newJob()
		}
		j.reconcile()
	}

	want := []int{0, 1, 3, 7, 15, 31, 63, 123, 183, 243, 303}
	if fmt.Sprint(sentAt) != fmt.Sprint(want) {
		t.Fatalf("stop re-sent at minutes %v, want %v", sentAt, want)
	}
	var state, node string
	if err := conn.QueryRowContext(ctx, `SELECT dvr_start_dispatch->>'state', dvr_start_dispatch->>'node_id'
		FROM foghorn.artifacts WHERE artifact_hash = 'settled-dec-1'`).Scan(&state, &node); err != nil {
		t.Fatal(err)
	}
	if state != DVRDispatchStateStopPending || node != "edge-us-1" {
		t.Fatalf("obligation after backing off: state=%q node=%q, want it kept for the node's acknowledgement", state, node)
	}
}

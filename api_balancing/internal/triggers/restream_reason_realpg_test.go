//go:build schema_verify

package triggers

import (
	"testing"

	"frameworks/api_balancing/internal/pushstatusoutbox"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
)

// Every reason an edge can report must fit the status outbox. A reason the table refuses fails on every
// retry, and its restream's final report with it.
func TestEveryRestreamReasonIsStored_RealPG(t *testing.T) {
	db := startFoghornTriggersRealPG(t)
	const tenant = "7a1e0000-0000-4000-8000-000000000931"
	for number, name := range ipcpb.RestreamReason_name {
		t.Run(name, func(t *testing.T) {
			code := restreamReasonCode(ipcpb.RestreamReason(number))
			if number != 0 && code == pushstatusoutbox.ReasonUnspecified {
				t.Errorf("%s has no reason code", name)
			}
			target := uuid.NewString()
			if err := pushstatusoutbox.Enqueue(t.Context(), db, target, tenant, "failed", code, nil, 1); err != nil {
				t.Fatalf("store %q: %v", code, err)
			}
			var stored string
			if err := db.QueryRowContext(t.Context(), `SELECT reason_code FROM foghorn.push_target_status_outbox WHERE target_id::text = $1`, target).Scan(&stored); err != nil || stored != code {
				t.Fatalf("stored reason = %q, %v; want %q", stored, err, code)
			}
		})
	}
	// Foghorn sets this reason itself when it refuses a target.
	if err := pushstatusoutbox.Enqueue(t.Context(), db, uuid.NewString(), tenant, "failed", pushstatusoutbox.ReasonBlockedDestination, nil, 1); err != nil {
		t.Fatalf("store %q: %v", pushstatusoutbox.ReasonBlockedDestination, err)
	}
}

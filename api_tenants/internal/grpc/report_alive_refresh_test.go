package grpc

import (
	"testing"
	"time"

	"frameworks/api_tenants/internal/database/quartermasterdb"
)

// A row just short of the refresh bound is skipped, the next report is lost
// and the one after it may use its whole time budget: the row must still be
// fresh for its reader when that report lands.
func TestEdgeLivenessOutlivesOneLostReport(t *testing.T) {
	const reportTimeout = 10 * time.Second // publishEdgeHealthSnapshot in api_balancing/cmd/foghorn
	for name, bound := range map[string]struct {
		refresh int32
		window  time.Duration
	}{
		"service instance":         {quartermasterdb.HealthRefreshAfterSeconds(defaultPhysicalEndpointStaleSeconds, foghornEdgeReportGap), defaultPhysicalEndpointStaleSeconds * time.Second},
		"edge heartbeat":           {edgeHeartbeatRefreshAfterSeconds, edgeHeartbeatReaderWindow},
		"control-cell observation": {controlCellObservationRefreshAfterSeconds, controlCellObservationWindow},
	} {
		oldest := time.Duration(bound.refresh)*time.Second + 2*foghornEdgeSnapshotInterval + reportTimeout
		if bound.refresh <= 0 || oldest >= bound.window {
			t.Errorf("%s: refresh bound %ds lets a row reach %s after one lost report, reader window is %s", name, bound.refresh, oldest, bound.window)
		}
	}
}

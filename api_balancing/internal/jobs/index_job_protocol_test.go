package jobs

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A sidecar that does not know index jobs transcodes the published asset, so a node that is too old, or
// whose version is unknown, is never chosen for one. Other jobs still accept an unknown version.
func TestIndexJobPlacementRequiresDeclaredSupport(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protocol  int32
		known     bool
		preferred bool
		writes    int64
		want      string
	}{
		{name: "too old", protocol: control.MediaIndexProtocolMin - 1, known: true, writes: 9},
		{name: "too old and preferred", protocol: control.MediaIndexProtocolMin - 1, known: true, preferred: true, writes: 9},
		{name: "unknown", protocol: control.MediaIndexProtocolMin, writes: 9},
		{name: "unknown and preferred", protocol: control.MediaIndexProtocolMin, preferred: true, writes: 9},
		{name: "supported", protocol: control.MediaIndexProtocolMin, known: true, writes: 9, want: "edge"},
		{name: "supported and preferred", protocol: control.MediaIndexProtocolMin, known: true, preferred: true, writes: 9, want: "edge"},
		{name: "writes a newer index", protocol: control.MediaIndexProtocolMin, known: true, writes: 10, want: "edge"},
		{name: "writes an older index", protocol: control.MediaIndexProtocolMin, known: true, preferred: true, writes: 8},
		{name: "has not reported its versions", protocol: control.MediaIndexProtocolMin, known: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			previousAccess, previousFeatures := clusterAccessibleForTenant, nodeControlFeatures
			clusterAccessibleForTenant = func(context.Context, string, string) bool { return true }
			nodeControlFeatures = func(context.Context, string) (control.ControlFeatures, bool) {
				return control.ControlFeaturesForProtocol(tc.protocol), tc.known
			}
			t.Cleanup(func() { clusterAccessibleForTenant, nodeControlFeatures = previousAccess, previousFeatures })
			touchInCluster(sm, "edge", routeTestCluster)
			setNodeProcessing(sm, "edge", true, 8, 0)
			if tc.writes > 0 {
				sm.SetNodeMediaIndexRules("edge", []*ipcpb.MediaIndexRule{{Format: "mkv", Version: tc.writes}})
			}

			job := originJob()
			job.JobType = mist.ProcessingJobTypeIndex
			job.SourceParams = sql.NullString{String: `{"index_format":"mkv","index_version":"9"}`, Valid: true}
			if tc.preferred {
				job.PreferredNode.String, job.PreferredNode.Valid = "edge", true
			}
			if id, reason, _ := routeProcessingJobWithInventory(t.Context(), job, newProcessingTickInventory(true)); id != tc.want {
				t.Fatalf("index job routed to %q (%s), want %q", id, reason, tc.want)
			}
			job.JobType = "transcode"
			if id, reason, _ := routeProcessingJobWithInventory(t.Context(), job, newProcessingTickInventory(true)); id != "edge" {
				t.Fatalf("transcode job routed to %q (%s), want edge", id, reason)
			}
		})
	}
}

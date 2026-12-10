package grpc

import (
	"database/sql"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPreviewIngestClaimReadsReleasedAndAmbiguousClaims(t *testing.T) {
	now := time.Date(2026, 12, 10, 2, 11, 40, 0, time.UTC)
	stamp := func(at time.Time) sql.NullTime { return sql.NullTime{Time: at, Valid: true} }
	cluster := sql.NullString{String: "staging-media-eu", Valid: true}
	cases := []struct {
		name    string
		row     commodoredb.GetPlacementPreviewStreamRow
		cluster string
		code    codes.Code
	}{
		{name: "never published", row: commodoredb.GetPlacementPreviewStreamRow{ObservedAt: now}},
		// Both release paths (ReleaseAbandonedPublisherLease and
		// ClearManagedStreamActiveCluster) clear the cluster and stamp the
		// release time, so every stream that has published ends in this shape.
		{name: "released claim", row: commodoredb.GetPlacementPreviewStreamRow{ActiveIngestClusterUpdatedAt: stamp(now.Add(-2 * time.Second)), ObservedAt: now}},
		{name: "released claim with empty cluster", row: commodoredb.GetPlacementPreviewStreamRow{ActiveIngestClusterID: sql.NullString{Valid: true}, ActiveIngestClusterUpdatedAt: stamp(now.Add(-time.Hour)), ObservedAt: now}},
		{name: "fresh claim", row: commodoredb.GetPlacementPreviewStreamRow{ActiveIngestClusterID: cluster, ActiveIngestClusterUpdatedAt: stamp(now.Add(-time.Second)), ObservedAt: now}, cluster: "staging-media-eu"},
		{name: "lapsed claim", row: commodoredb.GetPlacementPreviewStreamRow{ActiveIngestClusterID: cluster, ActiveIngestClusterUpdatedAt: stamp(now.Add(-activeIngestLease)), ObservedAt: now}},
		{name: "claim without a stamp", row: commodoredb.GetPlacementPreviewStreamRow{ActiveIngestClusterID: cluster, ObservedAt: now}, code: codes.Unavailable},
		{name: "claim stamped after the read", row: commodoredb.GetPlacementPreviewStreamRow{ActiveIngestClusterID: cluster, ActiveIngestClusterUpdatedAt: stamp(now.Add(time.Second)), ObservedAt: now}, code: codes.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, until, err := previewIngestClaim(tc.row)
			if status.Code(err) != tc.code {
				t.Fatalf("code %v, want %v", status.Code(err), tc.code)
			}
			if got != tc.cluster {
				t.Fatalf("claim cluster %q, want %q", got, tc.cluster)
			}
			if got != "" && !until.Equal(tc.row.ActiveIngestClusterUpdatedAt.Time.Add(activeIngestLease)) {
				t.Fatalf("claim lease ends %s", until)
			}
		})
	}
}

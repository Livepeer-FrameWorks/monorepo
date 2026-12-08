package grpc

import (
	"fmt"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestGetPublicArtifactTotalsRequiresServiceAuthAndBoundsClusters(t *testing.T) {
	s, mock, done := placementServer(t)
	defer done()

	if _, err := s.GetPublicArtifactTotals(ctxAs("u1", "t1", "owner"), &commodorepb.GetPublicArtifactTotalsRequest{ClusterIds: []string{"a"}}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("tenant caller: %v, want PermissionDenied", err)
	}
	many := make([]string, maxPublicArtifactClusters+1)
	for i := range many {
		many[i] = fmt.Sprintf("c%d", i)
	}
	if _, err := s.GetPublicArtifactTotals(serviceCtx(), &commodorepb.GetPublicArtifactTotalsRequest{ClusterIds: many}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized list: %v, want InvalidArgument", err)
	}
	resp, err := s.GetPublicArtifactTotals(serviceCtx(), &commodorepb.GetPublicArtifactTotalsRequest{ClusterIds: []string{" ", ""}})
	if err != nil || len(resp.GetClusters()) != 0 {
		t.Fatalf("empty list: %v %v", resp, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGetPublicArtifactTotalsGroupsRowsPerCluster(t *testing.T) {
	s, mock, done := placementServer(t)
	defer done()
	mock.ExpectQuery("GetPublicArtifactTotals").
		WillReturnRows(sqlmock.NewRows([]string{"artifact_type", "cluster_id", "artifact_count", "total_bytes"}).
			AddRow("vod", "pub-a", 3, 350).
			AddRow("clip", "pub-a", 1, 30).
			AddRow("dvr", "pub-b", 2, 1000))

	resp, err := s.GetPublicArtifactTotals(serviceCtx(), &commodorepb.GetPublicArtifactTotalsRequest{ClusterIds: []string{"pub-b", "pub-a", "pub-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetClusters()) != 2 {
		t.Fatalf("clusters = %v", resp.GetClusters())
	}
	a, b := resp.GetClusters()[0], resp.GetClusters()[1]
	if a.GetClusterId() != "pub-a" || a.GetVod().GetCount() != 3 || a.GetVod().GetBytes() != 350 || a.GetClip().GetCount() != 1 || a.GetDvr() != nil {
		t.Fatalf("pub-a = %v", a)
	}
	if b.GetClusterId() != "pub-b" || b.GetDvr().GetCount() != 2 || b.GetDvr().GetBytes() != 1000 || b.GetVod() != nil {
		t.Fatalf("pub-b = %v", b)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

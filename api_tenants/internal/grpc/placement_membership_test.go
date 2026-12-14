package grpc

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// membershipRowSet builds GetPlacementMembership rows; AddRow leaves the
// cluster without a dedicated S3 bucket.
type membershipRowSet struct{ *sqlmock.Rows }

func membershipRows() membershipRowSet {
	return membershipRowSet{sqlmock.NewRows([]string{"cluster_id", "is_active", "s3_bucket", "s3_endpoint", "s3_region", "s3_prefix", "s3_prefix_present", "node_id", "admission_enabled", "observed_at"})}
}

func (r membershipRowSet) AddRow(cluster string, active bool, node string, admission bool, at time.Time) membershipRowSet {
	return r.AddBackedRow(cluster, active, &quartermasterpb.ClusterStorageBacking{}, node, admission, at)
}

func (r membershipRowSet) AddBackedRow(cluster string, active bool, backing *quartermasterpb.ClusterStorageBacking, node string, admission bool, at time.Time) membershipRowSet {
	r.Rows.AddRow(cluster, active, backing.GetS3Bucket(), backing.GetS3Endpoint(), backing.GetS3Region(), backing.GetS3Prefix(), backing.GetS3PrefixPresent(), node, admission, at)
	return r
}

func TestPlacementMembershipAuthAndInput(t *testing.T) {
	server := &QuartermasterServer{}
	request := &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: "cell"}
	if _, err := server.GetPlacementMembership(context.Background(), request); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("public membership access = %v", err)
	}
	for _, cell := range []string{"", " cell", "cell\n"} {
		if _, err := server.GetPlacementMembership(serviceCtx(), &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: cell}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("invalid cell %q = %v", cell, err)
		}
	}
}

func TestPlacementMembershipRevisionIgnoresReadInstant(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	rows := func(at time.Time, admission bool) membershipRowSet {
		return membershipRows().
			AddRow("empty", true, "", false, at).
			AddRow("own", true, "a", true, at).
			AddRow("own", true, "b", admission, at).
			AddRow("retired", false, "", false, at)
	}
	mock.ExpectQuery("GetPlacementMembership").
		WithArgs("cell").WillReturnRows(rows(now, true).Rows)
	mock.ExpectQuery("GetPlacementMembership").WithArgs("cell").WillReturnRows(rows(now.Add(time.Minute), true).Rows)
	mock.ExpectQuery("GetPlacementMembership").WithArgs("cell").WillReturnRows(rows(now, false).Rows)
	server := &QuartermasterServer{db: db}
	request := &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: "cell"}
	first, err := server.GetPlacementMembership(serviceCtx(), request)
	if err != nil || !first.GetComplete() || len(first.GetClusters()) != 3 || len(first.GetNodes()) != 2 || first.GetClusters()[2].GetIsActive() || !first.GetObservedAt().AsTime().Equal(now) {
		t.Fatalf("membership = %+v, %v", first, err)
	}
	later, err := server.GetPlacementMembership(serviceCtx(), request)
	if err != nil || later.GetRevision() != first.GetRevision() {
		t.Fatalf("a later read of the same membership changed the revision: %v %v", later, err)
	}
	drained, err := server.GetPlacementMembership(serviceCtx(), request)
	if err != nil || drained.GetRevision() == first.GetRevision() {
		t.Fatalf("a drained node did not change the revision: %v %v", drained, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPlacementMembershipPublishesStorageBacking(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	dedicated := &quartermasterpb.ClusterStorageBacking{S3Bucket: "media", S3Endpoint: "https://s3.example", S3Region: "eu-west-1", S3Prefix: "cell-a/", S3PrefixPresent: true}
	moved := &quartermasterpb.ClusterStorageBacking{S3Bucket: "media", S3Endpoint: "https://s3.example", S3Region: "eu-west-1", S3Prefix: "cell-b/", S3PrefixPresent: true}
	mock.ExpectQuery("GetPlacementMembership").WithArgs("cell").WillReturnRows(
		membershipRows().AddBackedRow("dedicated", true, dedicated, "a", true, now).AddBackedRow("dedicated", true, dedicated, "b", true, now).AddRow("pooled", true, "", false, now).Rows)
	mock.ExpectQuery("GetPlacementMembership").WithArgs("cell").WillReturnRows(
		membershipRows().AddBackedRow("dedicated", true, moved, "a", true, now).AddBackedRow("dedicated", true, moved, "b", true, now).AddRow("pooled", true, "", false, now).Rows)
	server := &QuartermasterServer{db: db}
	request := &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: "cell"}
	first, err := server.GetPlacementMembership(serviceCtx(), request)
	if err != nil || len(first.GetClusters()) != 2 {
		t.Fatalf("membership = %+v, %v", first, err)
	}
	if got := first.GetClusters()[0].GetStorageBacking(); !proto.Equal(got, dedicated) {
		t.Fatalf("dedicated backing = %+v, want %+v", got, dedicated)
	}
	if got := first.GetClusters()[1].GetStorageBacking(); got == nil || got.GetS3Bucket() != "" || got.GetS3PrefixPresent() {
		t.Fatalf("a cluster without a dedicated bucket must publish an empty backing, got %+v", got)
	}
	second, err := server.GetPlacementMembership(serviceCtx(), request)
	if err != nil || second.GetRevision() == first.GetRevision() {
		t.Fatalf("a changed storage prefix did not change the revision: %v %v", second, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPlacementMembershipCannotCertifyAmbiguousResults(t *testing.T) {
	now := time.Now().UTC()
	overflow := membershipRows()
	for index := range placementMembershipMaxNodes + 1 {
		overflow.AddRow("own", true, fmt.Sprintf("node-%d", index), true, now)
	}
	for _, tc := range []struct {
		name     string
		rows     membershipRowSet
		queryErr error
		code     codes.Code
	}{
		{"duplicate_node", membershipRows().AddRow("a", true, "node", true, now).AddRow("b", true, "node", true, now), nil, codes.Internal},
		{"snapshot_skew", membershipRows().AddRow("a", true, "", false, now).AddRow("b", true, "node", true, now.Add(time.Second)), nil, codes.Internal},
		{"node_bound", overflow, nil, codes.ResourceExhausted},
		{"owner_unavailable", membershipRowSet{}, errors.New("private database details"), codes.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			expected := mock.ExpectQuery("GetPlacementMembership")
			if tc.queryErr != nil {
				expected.WillReturnError(tc.queryErr)
			} else {
				expected.WillReturnRows(tc.rows.Rows)
			}
			result, err := (&QuartermasterServer{db: db}).GetPlacementMembership(serviceCtx(), &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: "cell"})
			if result != nil || status.Code(err) != tc.code {
				t.Fatalf("ambiguous membership = %+v, %v", result, err)
			}
		})
	}
}

func TestPlacementMembershipEmptyCellIsComplete(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery("GetPlacementMembership").WillReturnRows(membershipRows().Rows)
	result, err := (&QuartermasterServer{db: db}).GetPlacementMembership(serviceCtx(), &quartermasterpb.GetPlacementMembershipRequest{ControlCellId: "cell"})
	if err != nil || !result.GetComplete() || result.GetRevision() == "" || len(result.GetClusters()) != 0 || result.GetObservedAt() == nil {
		t.Fatalf("empty membership = %+v, %v", result, err)
	}
}

func TestPlacementMembershipFingerprintIsTheDigest(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(`(?s)SELECT md5\(format.*is_active.*s3_bucket.*s3_prefix.*infrastructure_clusters.*status = 'active'.*infrastructure_nodes.*node_type = 'edge'`).
		WillReturnRows(sqlmock.NewRows([]string{"fingerprint"}).AddRow("digest"))
	hub := newPeerWatchHub()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub.ctx = ctx
	_, wake, err := hub.subscribe()
	if err != nil {
		t.Fatal(err)
	}
	server := &QuartermasterServer{db: db, membershipWatch: hub}
	go server.RunPlacementMembershipWatcher(ctx, nil)
	deadline := time.Now().Add(2*peerChangeInterval + time.Second)
	for mock.ExpectationsWereMet() != nil {
		if time.Now().After(deadline) {
			t.Fatal("membership watcher never read the fingerprint")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The baseline read wakes subscribers once, so a change between their
	// initial view and the baseline still reaches them.
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("the baseline fingerprint read did not wake subscribers")
	}
}

package grpc

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// The access list reports whether the asking tenant may use private sources,
// not the cluster's flag.
func TestListClustersForTenantReportsTenantPrivateSourceUse(t *testing.T) {
	const tenant = "11111111-1111-4111-8111-111111111111"
	const other = "22222222-2222-4222-8222-222222222222"
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	rows := sqlmock.NewRows([]string{"cluster_id", "cluster_name", "access_level", "resource_limits", "allow_private_pull_sources",
		"owner_tenant_id", "cluster_class", "is_platform_official", "access_current", "created_at", "id"})
	cases := []struct {
		id, owner, class              string
		official, flag, current, want bool
	}{
		{"own", tenant, "tenant_private", false, true, true, true},
		{"own-unflagged", tenant, "tenant_private", false, false, true, false},
		{"shared", other, "tenant_private", false, true, true, true},
		{"platform", other, "platform_official", true, true, true, false},
		{"contradicting", tenant, "tenant_private", true, true, true, false},
		{"ownerless", "", "tenant_private", false, true, true, false},
		{"pending", other, "tenant_private", false, true, false, false},
	}
	for _, tc := range cases {
		rows.AddRow(tc.id, tc.id, "shared", nil, tc.flag, tc.owner, tc.class, tc.official, tc.current, now, tc.id)
	}
	mock.ExpectQuery(`SELECT COUNT`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(len(cases)))
	mock.ExpectQuery(`SELECT c\.cluster_id`).WillReturnRows(rows)
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	resp, err := NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil).
		ListClustersForTenant(ctx, &quartermasterpb.ListClustersForTenantRequest{TenantId: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetClusters()) != len(cases) {
		t.Fatalf("got %d clusters, want %d", len(resp.GetClusters()), len(cases))
	}
	for i, tc := range cases {
		if got := resp.GetClusters()[i]; got.GetClusterId() != tc.id || got.GetAllowPrivatePullSources() != tc.want {
			t.Errorf("%s = %+v, want %v", tc.id, got, tc.want)
		}
	}
}

// An owner turns the flag on only for a self-hosted customer cluster, which the
// write itself checks, and may turn it off on any cluster it owns.
func TestUpdateClusterLimitsOwnerPrivateSourceFlag(t *testing.T) {
	const owner = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name  string
		allow bool
		write string
	}{
		{"on", true, `WHERE cluster_id = \$2 AND owner_tenant_id = \$3::uuid AND cluster_class IN \('tenant_private', 'third_party_marketplace'\) AND deployment_model = 'self-hosted' AND COALESCE\(is_platform_official, false\) = false$`},
		{"off", false, `WHERE cluster_id = \$2 AND owner_tenant_id = \$3::uuid$`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectQuery(`owner_tenant_id`).WillReturnRows(sqlmock.NewRows([]string{"owner_tenant_id"}).AddRow(owner))
			mock.ExpectBegin()
			mock.ExpectExec(`UPDATE quartermaster\.infrastructure_clusters SET allow_private_pull_sources = \$1, updated_at = NOW\(\) ` + tc.write).
				WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectQuery(`owner_tenant_id`).WillReturnRows(sqlmock.NewRows([]string{"owner_tenant_id"}).AddRow(owner))
			mock.ExpectRollback()
			_, err = NewQuartermasterServer(db, logging.NewLogger(), nil, nil, nil, nil, nil).UpdateCluster(consentActor(owner, "user", "owner"),
				&quartermasterpb.UpdateClusterRequest{ClusterId: "cluster", AllowPrivatePullSources: proto.Bool(tc.allow)})
			want := codes.NotFound
			if tc.allow {
				want = codes.PermissionDenied
			}
			if status.Code(err) != want {
				t.Fatalf("owner flag change = %v, want %v", err, want)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

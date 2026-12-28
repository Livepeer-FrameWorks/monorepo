package grpc

import (
	"context"
	"errors"
	"testing"

	"frameworks/api_analytics_query/internal/metrics"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/methodaccess"
	grpcpkg "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPeriscopeMethodsKeepCustomersApart(t *testing.T) {
	recorder := &methodaccess.Recorder{}
	server := grpcpkg.NewServer(grpcpkg.ChainUnaryInterceptor(append(periscopeUnaryInterceptors(GRPCServerConfig{
		ReplayDB: recorder.DB(), Logger: logging.NewLogger(), Metrics: &metrics.Metrics{},
		ServiceToken: methodaccess.ServiceToken(), JWTSecret: methodaccess.JWTSecret(), ValidateSession: methodaccess.ValidateSession,
	}), methodaccess.Recover)...))
	registerPeriscopeServices(server, &PeriscopeServer{clickhouse: recorder.DB(), logger: logging.NewLogger()})

	methodaccess.Run(t, methodaccess.Check{
		Server: server, Audience: "periscope", Recorder: recorder, MaxListed: 19,
		Proofs: map[string]func(*testing.T){
			erasurepb.TenantErasureService_EraseTenantData_FullMethodName:           TestOnlyAServiceErasesAnAccount,
			periscopepb.AggregatedAnalyticsService_GetClusterBootOps_FullMethodName: TestClusterStatisticsNeedOwnershipOrOperatorRights,
			periscopepb.AggregatedAnalyticsService_GetClusterQoeOps_FullMethodName:  TestClusterStatisticsNeedOwnershipOrOperatorRights,
		},
		Listed: []methodaccess.Listed{
			{Kind: methodaccess.ServiceOnly, Reason: "calls of Commodore while it carries an account erasure out", Methods: []string{
				erasurepb.TenantErasureService_EraseOutsideSystem_FullMethodName,
				erasurepb.TenantErasureService_ListTenantAddresses_FullMethodName,
			}},
			{Kind: methodaccess.ServiceOnly, Reason: "aggregates over every tenant that the gateway authorizes or redacts before it answers", Methods: []string{
				periscopepb.AggregatedAnalyticsService_GetClusterWorkload_FullMethodName,
				periscopepb.NetworkObservationService_GetNetworkObservations_FullMethodName,
				periscopepb.PlatformAnalyticsService_GetPublicLiveBroadcasters_FullMethodName,
				periscopepb.PlatformAnalyticsService_GetPublicNetworkSummary_FullMethodName,
				periscopepb.PlatformAnalyticsService_ListTenantActivity_FullMethodName,
			}},
			{Kind: methodaccess.OperatorOnly, Reason: "platform figures and account activity across every tenant", Methods: []string{
				erasurepb.TenantErasureService_CountTenantData_FullMethodName,
				periscopepb.AggregatedAnalyticsService_GetAcquisitionCohortUsage_FullMethodName,
				periscopepb.AggregatedAnalyticsService_GetAcquisitionFunnel_FullMethodName,
				periscopepb.AggregatedAnalyticsService_GetNetworkUsage_FullMethodName,
				periscopepb.PlatformAnalyticsService_DiagnoseStreamRuntimeTotals_FullMethodName,
				periscopepb.PlatformAnalyticsService_GetNetworkLiveStats_FullMethodName,
				periscopepb.PlatformAnalyticsService_GetPlatformSignals_FullMethodName,
				periscopepb.PlatformAnalyticsService_ListAccountActivity_FullMethodName,
				periscopepb.PlatformAnalyticsService_ListAuthorizationDenials_FullMethodName,
				periscopepb.PlatformAnalyticsService_ListSharedAddressFacts_FullMethodName,
				periscopepb.PlatformAnalyticsService_ListTenantIngestSessions_FullMethodName,
				periscopepb.PlatformAnalyticsService_PreviewSignupNetworks_FullMethodName,
			}},
		},
	})
}

type clusterOwnershipStub struct {
	pages []*quartermasterpb.ListClustersResponse
	err   error
	calls int
}

func (s *clusterOwnershipStub) ListClustersByOwner(context.Context, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListClustersResponse, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.pages[s.calls-1], nil
}

func ownedClusters(next string, owner string, ids ...string) *quartermasterpb.ListClustersResponse {
	response := &quartermasterpb.ListClustersResponse{Pagination: &commonpb.CursorPaginationResponse{HasNextPage: next != "", EndCursor: &next}}
	for _, id := range ids {
		response.Clusters = append(response.Clusters, &quartermasterpb.InfrastructureCluster{ClusterId: id, OwnerTenantId: &owner})
	}
	return response
}

// The server has no database, so a call that is admitted would panic.
func TestOnlyAServiceErasesAnAccount(t *testing.T) {
	server := (&PeriscopeServer{}).tenantErasure()
	for name, ctx := range map[string]context.Context{
		"the account itself":  context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, methodaccess.TenantA),
		"another account":     context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, methodaccess.TenantB),
		"an API token":        context.WithValue(t.Context(), ctxkeys.KeyAuthType, "api_token"),
		"a platform operator": context.WithValue(context.WithValue(t.Context(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyPlatformOperator, true),
	} {
		_, err := server.EraseTenantData(ctx, &erasurepb.EraseTenantDataRequest{RequestId: methodaccess.ObjectID, TenantId: methodaccess.TenantA})
		if status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s: %v, want PermissionDenied", name, err)
		}
	}
}

func TestClusterStatisticsNeedOwnershipOrOperatorRights(t *testing.T) {
	cases := []struct {
		name, authType, role string
		operator             bool
		ownership            *clusterOwnershipStub
		clusters             []string
		code                 codes.Code // OK: the statistics were read
	}{
		{name: "owner of the cluster", authType: "jwt", role: "owner", ownership: &clusterOwnershipStub{pages: []*quartermasterpb.ListClustersResponse{ownedClusters("", methodaccess.TenantA, "a-1")}}, clusters: []string{"a-1"}},
		{name: "cluster on a later page", authType: "jwt", role: "owner", ownership: &clusterOwnershipStub{pages: []*quartermasterpb.ListClustersResponse{ownedClusters("next", methodaccess.TenantA, "a-1"), ownedClusters("", methodaccess.TenantA, "a-2")}}, clusters: []string{"a-2"}},
		{name: "another tenant's cluster", authType: "jwt", role: "owner", ownership: &clusterOwnershipStub{pages: []*quartermasterpb.ListClustersResponse{ownedClusters("", methodaccess.TenantA, "a-1")}}, clusters: []string{"b-1"}, code: codes.PermissionDenied},
		{name: "another tenant's cluster beside its own", authType: "jwt", role: "owner", ownership: &clusterOwnershipStub{pages: []*quartermasterpb.ListClustersResponse{ownedClusters("", methodaccess.TenantA, "a-1")}}, clusters: []string{"a-1", "b-1"}, code: codes.PermissionDenied},
		{name: "listed cluster with another owner", authType: "jwt", role: "owner", ownership: &clusterOwnershipStub{pages: []*quartermasterpb.ListClustersResponse{ownedClusters("", methodaccess.TenantB, "b-1")}}, clusters: []string{"b-1"}, code: codes.PermissionDenied},
		{name: "API token, another tenant's cluster", authType: "api_token", role: "owner", ownership: &clusterOwnershipStub{pages: []*quartermasterpb.ListClustersResponse{ownedClusters("", methodaccess.TenantA)}}, clusters: []string{"b-1"}, code: codes.PermissionDenied},
		{name: "member of the owning tenant", authType: "jwt", role: "member", ownership: &clusterOwnershipStub{}, clusters: []string{"a-1"}, code: codes.PermissionDenied},
		{name: "ownership lookup fails", authType: "jwt", role: "owner", ownership: &clusterOwnershipStub{err: errors.New("down")}, clusters: []string{"a-1"}, code: codes.Unavailable},
		{name: "operator", authType: "jwt", role: "member", operator: true, ownership: &clusterOwnershipStub{}, clusters: []string{"b-1"}},
		{name: "service", authType: "service", ownership: &clusterOwnershipStub{}, clusters: []string{"b-1"}},
	}
	calls := map[string]func(*PeriscopeServer, context.Context, []string) error{
		"boot": func(s *PeriscopeServer, ctx context.Context, clusters []string) error {
			_, err := s.GetClusterBootOps(ctx, &periscopepb.GetClusterBootOpsRequest{TenantId: methodaccess.TenantA, ClusterIds: clusters})
			return err
		},
		"qoe": func(s *PeriscopeServer, ctx context.Context, clusters []string) error {
			_, err := s.GetClusterQoeOps(ctx, &periscopepb.GetClusterQoeOpsRequest{TenantId: methodaccess.TenantA, ClusterIds: clusters})
			return err
		},
	}
	for method, call := range calls {
		for _, tc := range cases {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				recorder := &methodaccess.Recorder{}
				ownership := *tc.ownership
				server := &PeriscopeServer{clickhouse: recorder.DB(), clusterOwnership: &ownership, logger: logging.NewLogger()}
				ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, tc.authType)
				ctx = context.WithValue(ctx, ctxkeys.KeyRole, tc.role)
				ctx = context.WithValue(ctx, ctxkeys.KeyPlatformOperator, tc.operator)
				if tc.authType != "service" {
					ctx = context.WithValue(ctx, ctxkeys.KeyUserID, "user-1")
					ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, methodaccess.TenantA)
				}
				err := call(server, ctx, tc.clusters)
				if tc.code == codes.OK {
					// The recorder fails the statistics query it was reached by.
					if recorder.Statements() != 1 {
						t.Fatalf("statistics were not read: %v", err)
					}
					return
				}
				if status.Code(err) != tc.code || recorder.Statements() != 0 {
					t.Fatalf("err = %v after %d statistics reads, want %v and none", err, recorder.Statements(), tc.code)
				}
			})
		}
	}
}

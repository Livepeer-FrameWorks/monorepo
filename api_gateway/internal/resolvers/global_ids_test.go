package resolvers

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients"
	"frameworks/api_gateway/internal/clients/clientstest"
	"frameworks/api_gateway/internal/middleware"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Every mutation takes the ID its object's id field returns, and refuses the
// ID of another type before a service sees it.
func TestMutationsDecodeTheirOwnGlobalID(t *testing.T) {
	answer := errors.New("stop after the request")
	var received []string
	record := func(id string) error {
		received = append(received, id)
		return answer
	}
	logger := logging.NewLogger()
	logger.SetOutput(io.Discard)
	resolver := &Resolver{Logger: logger, Clients: &clients.ServiceClients{
		Quartermaster: &clientstest.FakeQuartermaster{
			CreateEnrollmentTokenFn: func(_ context.Context, req *quartermasterpb.CreateEnrollmentTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
				return nil, record(req.GetClusterId())
			},
			CreateClusterInviteFn: func(_ context.Context, req *quartermasterpb.CreateClusterInviteRequest) (*quartermasterpb.ClusterInvite, error) {
				return nil, record(req.GetClusterId())
			},
			UpdateTenantClusterFn: func(_ context.Context, req *quartermasterpb.UpdateTenantClusterRequest) error {
				return record(req.GetPrimaryClusterId())
			},
			EnableSelfHostingFn: func(_ context.Context, req *quartermasterpb.EnableSelfHostingRequest) (*quartermasterpb.EnableSelfHostingResponse, error) {
				return nil, record(req.GetControlClusterId())
			},
			CreateBootstrapTokenFn: func(_ context.Context, req *quartermasterpb.CreateBootstrapTokenRequest) (*quartermasterpb.CreateBootstrapTokenResponse, error) {
				return nil, record(req.GetClusterId())
			},
		},
		Commodore: &clientstest.FakeCommodore{
			UpdateAssetRetentionFn: func(_ context.Context, req *commodorepb.UpdateAssetRetentionRequest) (*commodorepb.UpdateAssetRetentionResponse, error) {
				return nil, record(req.GetTargetId())
			},
			ResetAssetRetentionFn: func(_ context.Context, req *commodorepb.ResetAssetRetentionRequest) (*commodorepb.UpdateAssetRetentionResponse, error) {
				return nil, record(req.GetTargetId())
			},
		},
	}}
	tenant := "50000000-0000-4000-8000-000000000001"
	user := &middleware.UserContext{UserID: "50000000-0000-4000-8000-000000000002", TenantID: tenant, Role: "owner", Permissions: []string{"streams:write", "infrastructure:write", "settings:write"}}
	ctx := context.WithValue(t.Context(), ctxkeys.KeyUser, user)
	ctx = context.WithValue(ctx, ctxkeys.KeyUserID, user.UserID)
	ctx = context.WithValue(ctx, ctxkeys.KeyTenantID, tenant)
	ctx = context.WithValue(ctx, ctxkeys.KeyRole, "owner")
	ctx = context.WithValue(ctx, ctxkeys.KeyAuthType, "jwt")
	ctx = context.WithValue(ctx, ctxkeys.KeyPermissions, user.Permissions)
	serviceCtx := context.WithValue(ctx, ctxkeys.KeyServiceToken, "token")
	days := 3

	for _, mutation := range []struct {
		name, typ string
		call      func(id string)
	}{
		{"createEnrollmentToken", globalid.TypeCluster, func(id string) { _, _ = resolver.DoCreateEnrollmentToken(ctx, id, nil, nil) }},
		{"createClusterInvite", globalid.TypeCluster, func(id string) {
			_, _ = resolver.DoCreateClusterInvite(ctx, model.CreateClusterInviteInput{ClusterID: id, InvitedTenantID: tenant})
		}},
		{"setPreferredCluster", globalid.TypeCluster, func(id string) { _, _ = resolver.DoSetPreferredCluster(ctx, id) }},
		{"createEdgeCluster", globalid.TypeCluster, func(id string) {
			_, _ = resolver.DoCreateEdgeCluster(ctx, model.CreateEdgeClusterInput{ClusterName: "edge", ControlClusterID: &id})
		}},
		{"createBootstrapToken", globalid.TypeCluster, func(id string) {
			_, _ = resolver.DoCreateBootstrapToken(serviceCtx, model.CreateBootstrapTokenInput{Name: "token", ClusterID: &id})
		}},
		{"updateMediaRetention", globalid.TypeClip, func(id string) {
			_, _ = resolver.DoUpdateMediaRetention(ctx, model.UpdateMediaRetentionInput{TargetType: model.MediaRetentionTargetClip, TargetID: id, RetentionDays: &days})
		}},
		{"resetMediaRetentionOverride", globalid.TypeVodAsset, func(id string) {
			_, _ = resolver.DoResetMediaRetentionOverride(ctx, model.ResetMediaRetentionOverrideInput{TargetType: model.MediaRetentionTargetVod, TargetID: id})
		}},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			for _, given := range []struct {
				id   string
				want []string
			}{
				{globalid.Encode(mutation.typ, "raw-id"), []string{"raw-id"}},
				{"raw-id", []string{"raw-id"}},
				{globalid.Encode(globalid.TypePushTarget, "raw-id"), nil},
			} {
				received = nil
				mutation.call(given.id)
				if !slices.Equal(received, given.want) {
					t.Errorf("%q reached the service as %q, want %q", given.id, received, given.want)
				}
			}
		})
	}
}

func TestPlacementInputsDecodeGlobalIDs(t *testing.T) {
	stream, cluster := globalid.Encode(globalid.TypeStream, "stream-1"), globalid.Encode(globalid.TypeCluster, "cluster-1")
	node := globalid.Encode(globalid.TypeInfrastructureNode, "node-1")

	scope, err := placementScopeInput(&model.MediaPlacementScopeInput{Kind: model.MediaPlacementScopeKindStream, StreamID: &stream})
	if err != nil || scope.GetStreamId() != "stream-1" {
		t.Errorf("scope = %v, %v", scope, err)
	}
	if _, scopeErr := placementScopeInput(&model.MediaPlacementScopeInput{Kind: model.MediaPlacementScopeKindStream, StreamID: &cluster}); scopeErr == nil {
		t.Error("a cluster ID was accepted as a stream scope")
	}
	selector, err := placementSelectorInput(&model.MediaPlacementSelectorInput{ClusterIds: []string{cluster, "cluster-2"}})
	if err != nil || !slices.Equal(selector.ClusterIDs, []string{"cluster-1", "cluster-2"}) {
		t.Errorf("selector = %v, %v", selector, err)
	}
	if _, selectorErr := placementSelectorInput(&model.MediaPlacementSelectorInput{ClusterIds: []string{stream}}); selectorErr == nil {
		t.Error("a stream ID was accepted as a cluster selector")
	}
	consent, err := capacityConsentInput(model.ReviewMediaCapacityConsentInput{ClusterID: cluster, ExpectedRevision: "0"})
	if err != nil || consent.GetClusterId() != "cluster-1" {
		t.Errorf("consent = %v, %v", consent, err)
	}
	location, refused := SourceLocationInputToProto(&model.SourceLocationInput{
		Mode: model.SourceLocationModeRestricted, Clusters: []*model.SourceLocationClusterInput{{ClusterID: cluster, NodeIds: []string{node}}}, AvoidNodeIds: []string{node},
	})
	if refused != nil || location.GetClusters()[0].GetClusterId() != "cluster-1" || location.GetClusters()[0].GetNodeIds()[0] != "node-1" || location.GetAvoidNodeIds()[0] != "node-1" {
		t.Errorf("source location = %v, %v", location, refused)
	}
	if _, refused = SourceLocationInputToProto(&model.SourceLocationInput{
		Mode: model.SourceLocationModeRestricted, Clusters: []*model.SourceLocationClusterInput{{ClusterID: node}},
	}); refused == nil {
		t.Error("a node ID was accepted as a source cluster")
	}
}

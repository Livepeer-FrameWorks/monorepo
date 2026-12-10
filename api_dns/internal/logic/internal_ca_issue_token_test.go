package logic

import (
	"context"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"google.golang.org/protobuf/types/known/structpb"
)

type issueTokenQuartermaster struct {
	kind string
}

func (q issueTokenQuartermaster) ValidateBootstrapTokenEx(context.Context, *quartermasterpb.ValidateBootstrapTokenRequest) (*quartermasterpb.ValidateBootstrapTokenResponse, error) {
	metadata, err := structpb.NewStruct(map[string]any{"purpose": "cert_sync", "node_id": "node-a"})
	if err != nil {
		return nil, err
	}
	return &quartermasterpb.ValidateBootstrapTokenResponse{Valid: true, Kind: q.kind, ClusterId: "cluster-a", Metadata: metadata}, nil
}

func (issueTokenQuartermaster) ListServiceInstances(context.Context, string, string, string, *commonpb.CursorPaginationRequest) (*quartermasterpb.ListServiceInstancesResponse, error) {
	return &quartermasterpb.ListServiceInstancesResponse{Instances: []*quartermasterpb.ServiceInstance{{ServiceId: "foghorn", Status: "running"}}}, nil
}

// Internal service certificates are mesh identities. Only Privateer's
// infrastructure_node issuance token authorizes one; edge_node is the kind
// tenants mint for their own edges, which never join the mesh.
func TestAuthorizeIssueAcceptsOnlyInfrastructureNodeTokens(t *testing.T) {
	for kind, allowed := range map[string]bool{"infrastructure_node": true, "edge_node": false, "service": false} {
		manager := NewInternalCAManager(nil, issueTokenQuartermaster{kind: kind}, logging.NewLogger(), "example.test")
		_, err := manager.authorizeIssue(context.Background(), "node-a", "foghorn", "token")
		if (err == nil) != allowed {
			t.Errorf("kind %s: authorized=%v, want %v (err=%v)", kind, err == nil, allowed, err)
		}
	}
}

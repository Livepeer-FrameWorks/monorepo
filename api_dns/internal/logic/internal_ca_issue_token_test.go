package logic

import (
	"context"
	"errors"
	"testing"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commonpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/common"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"

	"google.golang.org/protobuf/types/known/structpb"
)

type issueTokenQuartermaster struct {
	kind       string
	nodeStatus string
	nodeErr    error
	services   []string
	address    string
}

func (q issueTokenQuartermaster) GetNode(context.Context, string) (*quartermasterpb.NodeResponse, error) {
	return &quartermasterpb.NodeResponse{Node: &quartermasterpb.InfrastructureNode{NodeId: "node-a", Status: q.nodeStatus, PlatformServices: q.services, WireguardIp: &q.address}}, q.nodeErr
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
		manager := NewInternalCAManager(nil, issueTokenQuartermaster{kind: kind, address: testMachineAddress}, logging.NewLogger(), "example.test")
		_, err := manager.authorizeIssue(fromMachine(testMachineAddress), "node-a", "foghorn", "token")
		if (err == nil) != allowed {
			t.Errorf("kind %s: authorized=%v, want %v (err=%v)", kind, err == nil, allowed, err)
		}
	}
}

// Privateer on an evicted node keeps asking to renew the node's service
// certificates. Its instances are offline rather than stopped, so the node's
// own status decides. A node whose status cannot be read gets no certificate.
func TestAuthorizeIssueRefusesTerminalNode(t *testing.T) {
	for name, tc := range map[string]struct {
		status  string
		err     error
		allowed bool
	}{
		"active":      {status: quartermasterpb.NodeStatusActive, allowed: true},
		"maintenance": {status: quartermasterpb.NodeStatusMaintenance, allowed: true},
		"evicted":     {status: quartermasterpb.NodeStatusEvicted},
		"retired":     {status: quartermasterpb.NodeStatusRetired},
		"unreadable":  {status: quartermasterpb.NodeStatusActive, err: errors.New("unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			qm := issueTokenQuartermaster{kind: "infrastructure_node", nodeStatus: tc.status, nodeErr: tc.err, address: testMachineAddress}
			_, err := NewInternalCAManager(nil, qm, logging.NewLogger(), "example.test").authorizeIssue(fromMachine(testMachineAddress), "node-a", "foghorn", "token")
			if (err == nil) != tc.allowed {
				t.Fatalf("authorized=%v, want %v (err=%v)", err == nil, tc.allowed, err)
			}
		})
	}
}

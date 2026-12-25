package grpc

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

const (
	// certificateTokenPurpose marks the token with which a machine's mesh agent
	// asks Navigator for that machine's internal certificates.
	certificateTokenPurpose = "cert_sync"
	// certificateTokenMaxLifetime is the lifetime mesh agents ask for.
	certificateTokenMaxLifetime = 30 * 24 * time.Hour
)

// certificateTokenNode returns the node a certificate token is requested for,
// or "" when the request is for another token. Services make no other token
// that is bound to a purpose.
func certificateTokenNode(ctx context.Context, req *quartermasterpb.CreateBootstrapTokenRequest) (string, error) {
	fields := req.GetMetadata().AsMap()
	if fields["purpose"] == nil {
		return "", nil
	}
	if purpose, ok := fields["purpose"].(string); !ok || purpose != certificateTokenPurpose {
		if ctxkeys.IsPlatformOperator(ctx) {
			return "", nil
		}
		return "", status.Errorf(codes.PermissionDenied, "a service can bind a token only to the purpose %q", certificateTokenPurpose)
	}
	if req.GetKind() != "infrastructure_node" {
		return "", status.Errorf(codes.InvalidArgument, "a %q token must have kind infrastructure_node", certificateTokenPurpose)
	}
	nodeID, ok := fields["node_id"].(string)
	if !ok || nodeID == "" {
		return "", status.Errorf(codes.InvalidArgument, "a %q token must name its node_id", certificateTokenPurpose)
	}
	return nodeID, nil
}

// certificateTokenAddress returns the recorded private address of the node a
// certificate token is for. It refuses a caller that is not that machine and
// not a platform operator.
func (s *QuartermasterServer) certificateTokenAddress(ctx context.Context, queries *quartermasterdb.Queries, nodeID string) (string, error) {
	node, err := queries.GetNodeServicePolicy(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", status.Errorf(codes.NotFound, "node '%s' not found", nodeID)
	}
	if err != nil {
		return "", txStatusErrorf(err, codes.Internal, "database error: %v", err)
	}
	if !callerMaySpeakFor(ctx, node.WireguardIp) {
		s.recordMachineCallerRefusal(ctx, "create_certificate_token", "wrong_address", logging.Fields{"node_id": nodeID})
		return "", status.Errorf(codes.FailedPrecondition, "node %q can get a certificate token only from its recorded private network address", nodeID)
	}
	return node.WireguardIp, nil
}

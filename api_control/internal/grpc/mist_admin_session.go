package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/auth"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/authz"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	pkgdns "github.com/Livepeer-FrameWorks/monorepo/pkg/dns"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// Quartermaster lookup functions are package variables so tests can exercise
// the ownership policy without a real Quartermaster gRPC server.
var (
	mistAdminGetNodeOwner = func(s *CommodoreServer, ctx context.Context, nodeID string) (*quartermasterpb.NodeOwnerResponse, error) {
		if s.quartermasterClient == nil {
			return nil, fmt.Errorf("quartermaster client unavailable")
		}
		return s.quartermasterClient.GetNodeOwner(ctx, nodeID)
	}
	mistAdminGetCluster = func(s *CommodoreServer, ctx context.Context, clusterID string) (*quartermasterpb.ClusterResponse, error) {
		if s.quartermasterClient == nil {
			return nil, fmt.Errorf("quartermaster client unavailable")
		}
		return s.quartermasterClient.GetCluster(ctx, clusterID)
	}
)

// MintMistAdminSession returns a short-TTL JWT authorizing the caller to
// open the Mist admin UI on the named edge node.
//
// The Gateway resolver is the primary policy enforcer; this RPC is the
// second wall. Mist admin can read local files and run processes, so
// cluster ownership is the gate — not just a role string. Two
// non-negotiables here:
//
//  1. Identity comes from TRUSTED gRPC context (set by the gateway auth
//     middleware), not from the request body. The proto carries only the
//     target node_id; user_id / tenant_id / role are extracted server-
//     side. Callers cannot lift privileges by claiming a different
//     tenant in the request.
//
//  2. Ownership is verified against Quartermaster. The caller must be an
//     owner/admin in the cluster's owner tenant; holders of the
//     platform_operator grant are allowed as break-glass.
//
// The token names the credential it was minted with, which
// ValidateMistAdminSession checks again on every use.
func (s *CommodoreServer) MintMistAdminSession(ctx context.Context, req *commodorepb.MintMistAdminSessionRequest) (*commodorepb.MintMistAdminSessionResponse, error) {
	nodeID := strings.TrimSpace(req.GetNodeId())
	if nodeID == "" {
		return nil, status.Error(codes.InvalidArgument, "node_id is required")
	}

	trustedUserID, trustedTenantID, err := extractUserContext(ctx)
	if err != nil {
		return nil, err
	}
	if authErr := requireNodeAction(ctx, trustedTenantID, "infrastructure:write", authz.ActionAdminMistNode); authErr != nil {
		return nil, authErr
	}
	trustedRole := strings.TrimSpace(ctxkeys.GetRole(ctx))
	// The platform-operator grant rides the JWT that this service's gRPC
	// interceptor validated itself (same trust basis as role/tenant), so the
	// break-glass arm reads it from the verified claims, not a forwarded bool.
	trustedPlatformOperator := ctxkeys.IsPlatformOperator(ctx)

	grant := auth.MistAdminSessionGrant{
		UserID: trustedUserID, TenantID: trustedTenantID, Role: trustedRole,
		PlatformOperator: trustedPlatformOperator, SessionID: ctxkeys.GetSessionID(ctx),
	}
	switch ctxkeys.GetAuthType(ctx) {
	case "api_token":
		grant.APITokenID = ctxkeys.GetAPITokenID(ctx)
		if grant.APITokenID == "" {
			return nil, status.Error(codes.PermissionDenied, privateNodeAccessDenied)
		}
	case "wallet":
		grant.WalletAddress = ctxkeys.GetWalletAddress(ctx)
		if grant.WalletAddress == "" {
			return nil, status.Error(codes.PermissionDenied, privateNodeAccessDenied)
		}
	}

	ownerResp, err := mistAdminGetNodeOwner(s, ctx, nodeID)
	if err != nil {
		s.logger.WithError(err).WithField("node_id", nodeID).Warn("MintMistAdminSession: GetNodeOwner failed")
		if status.Code(err) == codes.NotFound {
			if !trustedPlatformOperator {
				return nil, status.Error(codes.PermissionDenied, "node admin access denied")
			}
			return nil, status.Error(codes.NotFound, "node not found")
		}
		return nil, status.Errorf(codes.Internal, "resolve node owner: %v", err)
	}
	clusterID := strings.TrimSpace(ownerResp.GetClusterId())
	if clusterID == "" {
		if !trustedPlatformOperator {
			return nil, status.Error(codes.PermissionDenied, "node admin access denied")
		}
		return nil, status.Error(codes.NotFound, "node has no cluster")
	}
	if !mayAdminMistNode(ctx, ownerResp, trustedTenantID, trustedRole, trustedPlatformOperator) {
		s.logger.WithFields(logging.Fields{
			"node_id":           nodeID,
			"cluster_id":        clusterID,
			"trusted_user_id":   trustedUserID,
			"trusted_tenant_id": trustedTenantID,
			"trusted_role":      trustedRole,
		}).Warn("MintMistAdminSession denied: caller may not administer node")
		return nil, status.Error(codes.PermissionDenied, "node admin access denied")
	}
	// The caller may name the node by its registry UUID; the node's own control
	// connection carries the logical ID.
	nodeID = ownerResp.GetNodeId()
	clusterResp, err := mistAdminGetCluster(s, ctx, clusterID)
	if err != nil || clusterResp == nil || clusterResp.GetCluster() == nil {
		s.logger.WithError(err).WithField("cluster_id", clusterID).Warn("MintMistAdminSession: GetCluster failed")
		return nil, status.Errorf(codes.Internal, "resolve cluster: %v", err)
	}
	isPlatformOfficial := clusterResp.GetCluster().GetIsPlatformOfficial()

	settings := s.settings()
	secret := settings.JWTSecret
	grant.NodeID, grant.ClusterID = nodeID, clusterID
	token, exp, err := auth.GenerateMistAdminSessionJWT(grant, 0, secret)
	if err != nil {
		s.logger.WithError(err).Warn("MintMistAdminSession failed")
		return nil, status.Errorf(codes.Internal, "mint session: %v", err)
	}

	// Compose the public edge FQDN the same way Foghorn does, so the
	// gateway/webapp don't reinvent the string format. cluster_slug is
	// derived from cluster_id via SanitizeLabel — single source of truth
	// is pkg/dns.
	edgeDomain := pkgdns.EdgeNodeFQDN(
		nodeID,
		pkgdns.SanitizeLabel(clusterID),
		mistAdminRootDomain(settings),
	)

	s.logger.WithFields(logging.Fields{
		"user_id":              trustedUserID,
		"tenant_id":            trustedTenantID,
		"role":                 trustedRole,
		"node_id":              nodeID,
		"cluster_id":           clusterID,
		"is_platform_official": isPlatformOfficial,
		"edge_domain":          edgeDomain,
		"expires_at":           exp.Unix(),
	}).Info("Minted mist admin session token")
	// The audit event is the mint's only durable record, so the token is
	// returned only once the event has committed.
	if err := s.enqueueEventOwnTx(ctx, s.buildMistAdminSessionMintedEvent(trustedUserID, trustedTenantID, nodeID, clusterID), nil); err != nil {
		s.logger.WithError(err).WithField("node_id", nodeID).Error("MintMistAdminSession: audit event not recorded")
		return nil, status.Error(codes.Internal, "failed to record admin session")
	}
	return &commodorepb.MintMistAdminSessionResponse{
		Token:      token,
		ExpiresAt:  exp.Unix(),
		EdgeDomain: edgeDomain,
	}, nil
}

// mistAdminRootDomain resolves the platform root domain with the same
// precedence populateTieredDomains uses, defaulting to frameworks.network.
func mistAdminRootDomain(settings RuntimeSettings) string {
	rootDomain := settings.rootDomain()
	if rootDomain == "" {
		rootDomain = "frameworks.network"
	}
	return rootDomain
}

// mayAdminMistNode decides whether an identity may administer a node as
// Quartermaster describes it now. A retired or evicted node has no
// administration at all. Disabling a cluster ends its owner's access but keeps
// break-glass, which the containment of that cluster can need.
func mayAdminMistNode(ctx context.Context, node *quartermasterpb.NodeOwnerResponse, tenantID, role string, platformOperator bool) bool {
	switch node.GetNodeStatus() {
	case quartermasterpb.NodeStatusRetired, quartermasterpb.NodeStatusEvicted:
		return false
	}
	if !node.GetClusterIsActive() && !platformOperator {
		return false
	}
	return auth.CanAdminMistNode(ctx, strings.TrimSpace(node.GetOwnerTenantId()), tenantID, role, platformOperator)
}

// ValidateMistAdminSession verifies a session token against the node the
// caller (Foghorn) says is the connected Helmsman's nodeID, and then against
// current authority: the user's account and role, the credential the session
// was minted with, and the node's owner, cluster and status. State that cannot
// be read is an error, never a valid session. Helmsman bounds how often it
// asks (mistAdminSessionCacheTTL).
func (s *CommodoreServer) ValidateMistAdminSession(ctx context.Context, req *commodorepb.ValidateMistAdminSessionRequest) (*commodorepb.ValidateMistAdminSessionResponse, error) {
	if req.GetToken() == "" || req.GetExpectedNodeId() == "" {
		return &commodorepb.ValidateMistAdminSessionResponse{Valid: false}, nil
	}
	secret := s.settings().JWTSecret
	claims, err := auth.ValidateMistAdminSessionJWT(req.GetToken(), secret, req.GetExpectedNodeId())
	if err != nil {
		// The error is one of pkg/auth's fixed session errors.
		s.logger.WithFields(logging.Fields{
			"node_id": req.GetExpectedNodeId(), "reason": err.Error(),
		}).Info("Mist admin session refused")
		return &commodorepb.ValidateMistAdminSessionResponse{Valid: false}, nil //nolint:nilerr // answered in the response
	}
	principal, err := commodoredb.New(s.db).GetMistAdminPrincipal(ctx, commodoredb.GetMistAdminPrincipalParams{
		UserID: claims.UserID, TenantID: claims.TenantID,
		SessionID: claims.SessionID, ApiTokenID: claims.APITokenID, WalletAddress: claims.WalletAddress,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return s.rejectMistAdminSession(claims, "user no longer exists"), nil
	}
	if err != nil {
		s.logger.WithError(err).WithField("tenant_id", claims.TenantID).Error("Failed to read the principal of a mist admin session")
		return nil, status.Error(codes.Unavailable, "session state unavailable")
	}
	if !principal.AccountActive || !principal.CredentialActive {
		return s.rejectMistAdminSession(claims, "account or credential no longer active"), nil
	}
	// iat has whole-second precision, so a session minted in the revocation's
	// second counts as revoked.
	if principal.SessionsRevokedAt.Valid &&
		(claims.IssuedAt == nil || claims.IssuedAt.Unix() <= principal.SessionsRevokedAt.Time.Unix()) {
		return s.rejectMistAdminSession(claims, "user's sessions were revoked"), nil
	}

	node, err := mistAdminGetNodeOwner(s, ctx, claims.NodeID)
	if status.Code(err) == codes.NotFound {
		return s.rejectMistAdminSession(claims, "node no longer exists"), nil
	}
	if err != nil {
		s.logger.WithError(err).WithField("node_id", claims.NodeID).Error("Failed to read the node of a mist admin session")
		return nil, status.Error(codes.Unavailable, "node state unavailable")
	}
	if node.GetNodeId() != claims.NodeID || node.GetClusterId() != claims.ClusterID {
		return s.rejectMistAdminSession(claims, "node moved to another cluster"), nil
	}
	if !mayAdminMistNode(ctx, node, claims.TenantID, principal.Role, claims.PlatformOperator && principal.PlatformOperator) {
		return s.rejectMistAdminSession(claims, "user may no longer administer the node"), nil
	}
	return &commodorepb.ValidateMistAdminSessionResponse{
		Valid:     true,
		UserId:    claims.UserID,
		TenantId:  claims.TenantID,
		Role:      principal.Role,
		NodeId:    claims.NodeID,
		ClusterId: claims.ClusterID,
		ExpiresAt: claims.ExpiresAt.Unix(),
	}, nil
}

// rejectMistAdminSession answers for a genuine token whose authority is gone.
func (s *CommodoreServer) rejectMistAdminSession(claims *auth.MistAdminSessionClaims, reason string) *commodorepb.ValidateMistAdminSessionResponse {
	s.logger.WithFields(logging.Fields{
		"node_id": claims.NodeID, "user_id": claims.UserID, "tenant_id": claims.TenantID, "reason": reason,
	}).Info("Mist admin session refused")
	return &commodorepb.ValidateMistAdminSessionResponse{Valid: false}
}

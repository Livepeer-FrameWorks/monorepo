package grpc

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"frameworks/api_tenants/internal/database/quartermasterdb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	protectedSystemTenant  = "system_tenant"
	containmentAccessLimit = 1000

	auditEnrollmentTokenRevoked = "enrollment_token_revoked"
	auditClusterInviteRevoked   = "cluster_invite_revoked"
	auditClusterDeactivated     = "cluster_deactivated"
	auditNodeEvictionAuthorized = "node_eviction_authorized"
)

func containmentTimestamp(value sql.NullTime) *timestamppb.Timestamp {
	if !value.Valid {
		return nil
	}
	return timestamppb.New(value.Time)
}

func containmentDirection(isTenant bool, yes, no string) string {
	if isTenant {
		return yes
	}
	return no
}

// AdminGetTenantInfrastructure reads what the tenant runs, and what could still
// bring a node or a tenant onto its clusters.
func (s *QuartermasterServer) AdminGetTenantInfrastructure(ctx context.Context, req *quartermasterpb.AdminGetTenantInfrastructureRequest) (*quartermasterpb.AdminGetTenantInfrastructureResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	parsed, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	tenantID, q := parsed.String(), quartermasterdb.New(s.db)
	fail := func(what string, err error) (*quartermasterpb.AdminGetTenantInfrastructureResponse, error) {
		return nil, status.Errorf(codes.Internal, "read tenant %s: %v", what, err)
	}
	tenant, err := q.GetContainmentTenant(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "tenant not found")
	}
	if err != nil {
		return fail("record", err)
	}
	out := &quartermasterpb.AdminGetTenantInfrastructureResponse{TenantId: tenantID, TenantName: tenant.Name}
	if tenant.IsSystem {
		out.ProtectedReason = protectedSystemTenant
	}
	clusters, err := q.ListContainmentClusters(ctx, tenantID)
	if err != nil {
		return fail("clusters", err)
	}
	for _, row := range clusters {
		out.Clusters = append(out.Clusters, &quartermasterpb.TenantOwnedCluster{
			ClusterId: row.ClusterID, ClusterName: row.ClusterName, ClusterClass: row.ClusterClass,
			DeploymentModel: row.DeploymentModel, IsActive: row.IsActive, OtherTenants: row.OtherTenants,
		})
	}
	nodes, err := q.ListContainmentNodes(ctx, tenantID)
	if err != nil {
		return fail("nodes", err)
	}
	for _, row := range nodes {
		out.Nodes = append(out.Nodes, &quartermasterpb.TenantOwnedNode{
			NodeId: row.NodeID, NodeName: row.NodeName, ClusterId: row.ClusterID, NodeType: row.NodeType,
			Status: row.Status, LastHeartbeat: containmentTimestamp(row.LastHeartbeat), ClusterActive: row.ClusterActive,
		})
	}
	tokens, err := q.ListContainmentEnrollmentTokens(ctx, tenantID)
	if err != nil {
		return fail("enrollment tokens", err)
	}
	for _, row := range tokens {
		token := &quartermasterpb.TenantEnrollmentTokenEntry{
			Id: row.ID, Name: row.Name, TokenPrefix: row.TokenPrefix, Kind: row.Kind, ClusterId: row.ClusterID,
			UsageCount: row.UsageCount, ExpiresAt: timestamppb.New(row.ExpiresAt),
		}
		if row.UsageLimit.Valid {
			token.UsageLimit = &row.UsageLimit.Int32
		}
		out.EnrollmentTokens = append(out.EnrollmentTokens, token)
	}
	invites, err := q.ListContainmentInvites(ctx, tenantID)
	if err != nil {
		return fail("cluster invites", err)
	}
	for _, row := range invites {
		out.PendingInvites = append(out.PendingInvites, &quartermasterpb.TenantInviteEntry{
			Id: row.ID, ClusterId: row.ClusterID, OwnerTenantId: row.OwnerTenantID, InvitedTenantId: row.InvitedTenantID,
			Direction: containmentDirection(row.OwnerTenantID == tenantID, "sent", "received"), ExpiresAt: containmentTimestamp(row.ExpiresAt),
		})
	}
	access, err := q.ListContainmentAccess(ctx, quartermasterdb.ListContainmentAccessParams{TenantID: tenantID, RowLimit: containmentAccessLimit + 1})
	if err != nil {
		return fail("cluster access", err)
	}
	if out.AccessTruncated = len(access) > containmentAccessLimit; out.AccessTruncated {
		access = access[:containmentAccessLimit]
	}
	for _, row := range access {
		out.Access = append(out.Access, &quartermasterpb.TenantClusterAccessEntry{
			ClusterId: row.ClusterID, TenantId: row.TenantID, Direction: containmentDirection(row.TenantID == tenantID, "held", "granted"),
			AccessSource: row.AccessSource, SubscriptionStatus: row.SubscriptionStatus, IsActive: row.IsActive, PlatformOwnedCluster: row.PlatformOwned,
		})
	}
	history, err := q.ListOperatorTenantAudit(ctx, tenantID)
	if err != nil {
		return fail("operator history", err)
	}
	for _, row := range history {
		out.OperatorHistory = append(out.OperatorHistory, &quartermasterpb.InfrastructureOperatorAuditEntry{
			Id: row.ID, ActorUserId: row.ActorUserID, TargetId: row.TargetID, Action: row.Action, Reason: row.Reason, CreatedAt: timestamppb.New(row.CreatedAt),
		})
	}
	return out, nil
}

// containmentChange is one operator change to a target of a tenant.
type containmentChange struct {
	tenantID, targetID, actorID string
	// detail is the JSON object stored with the audit entry.
	detail string
}

// containTenant checks the request, runs apply in a transaction and records the
// reason in it when apply reports a change.
func (s *QuartermasterServer) containTenant(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest, action string, uuidTarget bool, apply func(*sql.Tx, *containmentChange) (bool, error)) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	targetID, reason := strings.TrimSpace(req.GetTargetId()), strings.TrimSpace(req.GetReason())
	if targetID == "" || reason == "" {
		return nil, status.Error(codes.InvalidArgument, "target_id and reason are required")
	}
	if uuidTarget {
		target, parseErr := uuid.Parse(targetID)
		if parseErr != nil {
			return nil, status.Error(codes.InvalidArgument, "target_id must be a UUID")
		}
		targetID = target.String()
	}
	changed := false
	err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		q := quartermasterdb.New(tx)
		record, txErr := q.GetContainmentTenant(ctx, tenant.String())
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "tenant not found")
		}
		if txErr != nil {
			return txErr
		}
		if record.IsSystem {
			return status.Errorf(codes.FailedPrecondition, "the tenant cannot be contained: %s", protectedSystemTenant)
		}
		change := &containmentChange{tenantID: tenant.String(), targetID: targetID, actorID: middleware.GetUserID(ctx), detail: "{}"}
		if changed, txErr = apply(tx, change); txErr != nil || !changed {
			return txErr
		}
		return q.RecordOperatorTenantAudit(ctx, quartermasterdb.RecordOperatorTenantAuditParams{
			TenantID: change.tenantID, ActorUserID: change.actorID, TargetID: targetID, Action: action, Reason: reason, Detail: change.detail,
		})
	})
	if err != nil {
		return nil, retryableTxStatus(err, "tenant containment")
	}
	return &quartermasterpb.AdminTenantInfrastructureChangeResult{TenantId: tenant.String(), TargetId: targetID, Changed: changed}, nil
}

// AdminRevokeTenantEnrollmentToken deletes an enrollment token of the tenant.
// The audit entry keeps the token's metadata.
func (s *QuartermasterServer) AdminRevokeTenantEnrollmentToken(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return s.containTenant(ctx, req, auditEnrollmentTokenRevoked, true, func(tx *sql.Tx, change *containmentChange) (bool, error) {
		q := quartermasterdb.New(tx)
		metadata, err := q.LockContainmentEnrollmentToken(ctx, quartermasterdb.LockContainmentEnrollmentTokenParams{TokenID: change.targetID, TenantID: change.tenantID})
		if errors.Is(err, sql.ErrNoRows) {
			// A revoked token has no row, only the entry of its revocation.
			revoked, auditErr := q.OperatorTenantAuditExists(ctx, quartermasterdb.OperatorTenantAuditExistsParams{TenantID: change.tenantID, TargetID: change.targetID, Action: auditEnrollmentTokenRevoked})
			if auditErr == nil && !revoked {
				return false, status.Error(codes.NotFound, "enrollment token not found in tenant")
			}
			return false, auditErr
		}
		if err != nil {
			return false, err
		}
		change.detail = metadata
		rows, err := q.RevokeBootstrapToken(ctx, change.targetID)
		return rows > 0, err
	})
}

// AdminRevokeTenantClusterInvite revokes a pending invite the tenant sent or
// received. An accepted invite is a grant and is left as it is.
func (s *QuartermasterServer) AdminRevokeTenantClusterInvite(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return s.containTenant(ctx, req, auditClusterInviteRevoked, true, func(tx *sql.Tx, change *containmentChange) (bool, error) {
		invite, err := quartermasterdb.New(tx).LockContainmentInvite(ctx, quartermasterdb.LockContainmentInviteParams{InviteID: change.targetID, TenantID: change.tenantID})
		if errors.Is(err, sql.ErrNoRows) {
			return false, status.Error(codes.NotFound, "cluster invite not found in tenant")
		}
		if err != nil || invite.Status != "pending" {
			return false, err
		}
		return true, s.revokeClusterInviteTx(ctx, tx, change.targetID, invite.ClusterID, invite.OwnerTenantID, change.actorID)
	})
}

// AdminDeactivateTenantCluster deactivates a cluster the tenant owns. The owner
// cannot enable it again.
func (s *QuartermasterServer) AdminDeactivateTenantCluster(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return s.containTenant(ctx, req, auditClusterDeactivated, false, func(tx *sql.Tx, change *containmentChange) (bool, error) {
		q := quartermasterdb.New(tx)
		cluster, err := q.LockContainmentCluster(ctx, quartermasterdb.LockContainmentClusterParams{ClusterID: change.targetID, TenantID: change.tenantID})
		if errors.Is(err, sql.ErrNoRows) {
			return false, status.Error(codes.NotFound, "cluster not found in tenant")
		}
		if err != nil {
			return false, err
		}
		if cluster.PlatformOwned {
			return false, status.Error(codes.FailedPrecondition, "platform-owned clusters are never contained")
		}
		if !cluster.IsActive {
			return false, nil
		}
		inactive := false
		if _, err = q.UpdateClusterFields(ctx, change.targetID, quartermasterdb.ClusterUpdate{IsActive: &inactive, OnlyOwnedBy: change.tenantID}); err != nil {
			return false, err
		}
		return true, s.recordClusterUpdateTx(ctx, tx, change.targetID, change.tenantID, change.actorID, true)
	})
}

// AdminAuthorizeTenantNodeEviction records why a node is evicted, after checking
// that the tenant owns it and runs it itself. It does not change the node.
func (s *QuartermasterServer) AdminAuthorizeTenantNodeEviction(ctx context.Context, req *quartermasterpb.AdminTenantInfrastructureChangeRequest) (*quartermasterpb.AdminTenantInfrastructureChangeResult, error) {
	return s.containTenant(ctx, req, auditNodeEvictionAuthorized, false, func(tx *sql.Tx, change *containmentChange) (bool, error) {
		node, err := quartermasterdb.New(tx).LockContainmentNode(ctx, quartermasterdb.LockContainmentNodeParams{NodeID: change.targetID, TenantID: change.tenantID})
		if errors.Is(err, sql.ErrNoRows) {
			return false, status.Error(codes.NotFound, "node not found in tenant")
		}
		if err != nil {
			return false, err
		}
		if node.PlatformRun {
			return false, status.Error(codes.FailedPrecondition, "nodes run by the platform are never contained")
		}
		return !nodeStatusIsTerminal(node.Status), nil
	})
}

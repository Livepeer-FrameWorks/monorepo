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
)

// spentTokenReason says why a stored token can no longer be used, or "" when it
// can. A token without a usage limit is spent by its first use.
func spentTokenReason(row quartermasterdb.ValidatedBootstrapTokenRow) string {
	switch {
	case !row.UsageLimit.Valid && row.UsedAt.Valid:
		return "already_used"
	case row.UsageLimit.Valid && row.UsageLimit.Int32 > 0 && row.UsageCount >= row.UsageLimit.Int32:
		return "usage_exceeded"
	case time.Now().After(row.ExpiresAt):
		return "expired"
	}
	return ""
}

// refuseEnrollmentToken answers an unknown, revoked, used and expired token
// alike: the holder needs a new token in every case, and a difference would
// tell which tokens existed. The log keeps the reason.
func (s *QuartermasterServer) refuseEnrollmentToken(ctx context.Context, queries *quartermasterdb.Queries, token string) error {
	row, err := queries.GetBootstrapTokenForValidation(ctx, hashBootstrapToken(token))
	fields := logging.Fields{"request_id": ctxkeys.GetRequestID(ctx)}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fields["reason"] = "not_found"
	case err != nil:
		fields["reason"], fields["error"] = "unknown", err
	default:
		fields["kind"], fields["tenant_id"], fields["cluster_id"] = row.Kind, row.TenantID.String, row.ClusterID.String
		if fields["reason"] = spentTokenReason(row); fields["reason"] == "" {
			fields["reason"] = "wrong_kind"
		}
	}
	s.logger.WithFields(fields).Warn("Refused an enrollment token")
	return status.Error(codes.Unauthenticated, "enrollment token not accepted")
}

// logEnrollmentConflict records the cluster a node is already in. The enrolling
// caller can belong to another tenant, so the refusal does not name it.
func (s *QuartermasterServer) logEnrollmentConflict(ctx context.Context, nodeID, currentClusterID, requestedClusterID string) {
	s.logger.WithFields(logging.Fields{
		"node_id": nodeID, "current_cluster_id": currentClusterID, "requested_cluster_id": requestedClusterID,
		"request_id": ctxkeys.GetRequestID(ctx),
	}).Warn("Refused to enroll a node that is in another cluster")
}

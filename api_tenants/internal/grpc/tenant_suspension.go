package grpc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
)

// errTenantSuspended marks a refusal by refuseSuspended.
var errTenantSuspended = errors.New("tenant suspended by a platform operator")

// refuseSuspended returns a status with the given code when an operator
// suspended one of the tenants or the owner of one of the clusters. In a
// transaction it holds their rows, so a concurrent suspension comes entirely
// before or after the caller's writes. The message does not say whose account
// is suspended, because the caller can belong to another tenant.
func (s *QuartermasterServer) refuseSuspended(ctx context.Context, queries *quartermasterdb.Queries, code codes.Code, clusterIDs []string, tenantIDs ...string) error {
	suspended, err := queries.LockAnyTenantSuspended(ctx, clusterIDs, tenantIDs)
	if err != nil {
		return txStatusErrorf(err, codes.Internal, "check tenant suspension: %v", err)
	}
	if !suspended {
		return nil
	}
	s.logger.WithFields(logging.Fields{"cluster_ids": clusterIDs, "tenant_ids": tenantIDs}).
		Warn("Refused an operation of a suspended tenant")
	return txStatusErrorf(errTenantSuspended, code, "this operation is not available for this tenant or cluster")
}

// SetTenantOperatorSuspension stores the suspension Commodore owns. Every
// applied change, an unsuspension included, revokes the tenant's usable
// enrollment tokens and pending invites: one issued while the suspension was
// still undelivered must not become usable when it is lifted.
func (s *QuartermasterServer) SetTenantOperatorSuspension(ctx context.Context, req *quartermasterpb.SetTenantOperatorSuspensionRequest) (*quartermasterpb.SetTenantOperatorSuspensionResponse, error) {
	if ctxkeys.GetAuthType(ctx) != "service" {
		return nil, status.Error(codes.PermissionDenied, "SetTenantOperatorSuspension requires service token auth")
	}
	tenantID := strings.TrimSpace(req.GetTenantId())
	if tenantID == "" || req.GetRevision() < 1 {
		return nil, status.Error(codes.InvalidArgument, "tenant_id and a positive revision required")
	}
	userID := middleware.GetUserID(ctx)
	var resp *quartermasterpb.SetTenantOperatorSuspensionResponse
	err := database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
		queries := quartermasterdb.New(tx)
		if _, err := queries.LockTenantUsableBootstrapTokens(ctx, tenantID); err != nil {
			return txStatusErrorf(err, codes.Internal, "lock enrollment tokens: %v", err)
		}
		stored, err := queries.LockTenantOperatorSuspension(ctx, tenantID)
		if errors.Is(err, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "tenant not found")
		}
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "lock tenant suspension: %v", err)
		}
		if req.GetRevision() <= stored.OperatorSuspensionRevision {
			resp = &quartermasterpb.SetTenantOperatorSuspensionResponse{Suspended: stored.Suspended, Revision: stored.OperatorSuspensionRevision}
			return nil
		}
		if err = queries.SetTenantOperatorSuspension(ctx, quartermasterdb.SetTenantOperatorSuspensionParams{
			Suspended: req.GetSuspended(), Revision: req.GetRevision(), TenantID: tenantID,
		}); err != nil {
			return txStatusErrorf(err, codes.Internal, "store tenant suspension: %v", err)
		}
		tokens, err := queries.ExpireTenantBootstrapTokens(ctx, tenantID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "revoke enrollment tokens: %v", err)
		}
		invites, err := queries.RevokeTenantPendingClusterInvites(ctx, tenantID)
		if err != nil {
			return txStatusErrorf(err, codes.Internal, "revoke cluster invites: %v", err)
		}
		for _, invite := range invites {
			if err = s.emitClusterEventTx(ctx, tx, eventClusterInviteRevoked, invite.OwnerTenantID, userID, invite.ClusterID, "cluster_invite", invite.ID, invite.ID, "", ""); err != nil {
				return txStatusErrorf(err, codes.Internal, "enqueue cluster_invite_revoked: %v", err)
			}
		}
		if err = s.emitTenantEventTx(ctx, tx, eventTenantUpdated, tenantID, userID, []string{"operator_suspended"}, nil); err != nil {
			return txStatusErrorf(err, codes.Internal, "enqueue tenant_updated: %v", err)
		}
		resp = &quartermasterpb.SetTenantOperatorSuspensionResponse{
			Suspended: req.GetSuspended(), Revision: req.GetRevision(), Applied: true,
			RevokedEnrollmentTokens: int32(tokens), RevokedInvites: int32(len(invites)),
		}
		return nil
	})
	if err != nil {
		return nil, retryableTxStatus(err, "commit tenant suspension")
	}
	if resp.GetApplied() {
		s.logger.WithFields(logging.Fields{
			"tenant_id": tenantID, "suspended": resp.GetSuspended(), "revision": resp.GetRevision(),
			"revoked_enrollment_tokens": resp.GetRevokedEnrollmentTokens(), "revoked_invites": resp.GetRevokedInvites(),
		}).Warn("Applied tenant operator suspension")
	}
	return resp, nil
}

// checkBootstrapTokenTenant reports whether a validated token belongs to a
// suspended tenant or cluster owner. With consume it also spends the token, in
// one transaction that a suspension leaves without effect.
func (s *QuartermasterServer) checkBootstrapTokenTenant(ctx context.Context, tokenHash string, row quartermasterdb.ValidatedBootstrapTokenRow, consume bool) (reason string, err error) {
	clusterIDs := slices.DeleteFunc([]string{row.ClusterID.String}, func(id string) bool { return id == "" })
	check := func(queries *quartermasterdb.Queries) error {
		return s.refuseSuspended(ctx, queries, codes.PermissionDenied, clusterIDs, row.TenantID.String)
	}
	if consume {
		err = database.WithRetryablePostgresTx(ctx, s.db, nil, func(tx *sql.Tx) error {
			reason = ""
			queries := quartermasterdb.New(tx)
			// Enrollment and suspension lock the token before the tenant.
			rows, consumeErr := queries.ConsumeBootstrapToken(ctx, tokenHash)
			if consumeErr != nil {
				return txStatusErrorf(consumeErr, codes.Internal, "failed to consume bootstrap token: %v", consumeErr)
			}
			if rows == 0 {
				reason = "already_used"
				return nil
			}
			return check(queries)
		})
	} else {
		err = database.RetryPostgres(ctx, database.DefaultRetryAttempts, 25*time.Millisecond, func() error {
			return check(quartermasterdb.New(s.db))
		})
	}
	if errors.Is(err, errTenantSuspended) {
		return "tenant_suspended", nil
	}
	if err != nil {
		return "", retryableTxStatus(err, "consume bootstrap token")
	}
	return reason, nil
}

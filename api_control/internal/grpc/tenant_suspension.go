package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/grpcutil"
	sharedauthority "github.com/Livepeer-FrameWorks/monorepo/pkg/mediaauthority"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	tenantUserPageDefault = 100
	tenantUserPageMax     = 500
)

// tenantSuspensionInput validates the caller, tenant and reason shared by
// suspension and its end.
func tenantSuspensionInput(ctx context.Context, tenantID, reason string) (string, string, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return "", "", err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(tenantID))
	if err != nil {
		return "", "", status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	if reason = strings.TrimSpace(reason); reason == "" {
		return "", "", status.Error(codes.InvalidArgument, "reason is required")
	}
	return tenant.String(), reason, nil
}

// AdminSuspendTenant refuses the tenant's access until it is unsuspended. It
// changes no user, wallet, API token or billing state: every path that grants
// access reads the suspension. Sessions are revoked and stay revoked. Only
// platform-operator JWTs may call it.
func (s *CommodoreServer) AdminSuspendTenant(ctx context.Context, req *commodorepb.AdminSuspendTenantRequest) (*commodorepb.AdminTenantSuspensionResponse, error) {
	tenantID, reason, err := tenantSuspensionInput(ctx, req.GetTenantId(), req.GetReason())
	if err != nil {
		return nil, err
	}
	if tenantID == s.systemTenantID.String() {
		return nil, status.Error(codes.FailedPrecondition, "the system tenant cannot be suspended")
	}
	actor := middleware.GetUserID(ctx)
	var response *commodorepb.AdminTenantSuspensionResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		response = nil
		q := commodoredb.New(tx)
		known, txErr := q.TenantHasLocalAccount(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		if !known {
			return status.Error(codes.NotFound, "tenant has no users or streams")
		}
		// The guard row serializes this with closure and with user creation and
		// activation, so no user is missed below.
		if txErr = q.EnsureTenantAccountState(ctx, tenantID); txErr != nil {
			return txErr
		}
		access, txErr := q.LockTenantAccountAccess(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		if access.ClosedAt.Valid {
			return status.Error(codes.FailedPrecondition, "tenant account is permanently closed")
		}
		if access.SuspendedAt.Valid {
			response = &commodorepb.AdminTenantSuspensionResponse{TenantId: tenantID, Suspended: true, SuspendedAt: timestamppb.New(access.SuspendedAt.Time), SuspendedBy: access.SuspendedBy}
			return nil
		}
		operators, txErr := q.CountActivePlatformOperators(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		if operators > 0 {
			return status.Error(codes.FailedPrecondition, "cannot suspend a tenant with an active platform operator")
		}
		suspendedAt, txErr := q.SuspendTenantAccount(ctx, commodoredb.SuspendTenantAccountParams{TenantID: tenantID, SuspendedBy: actor, Reason: reason})
		if txErr != nil {
			return txErr
		}
		users, txErr := q.ListTenantAccountUsers(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		for _, userID := range users {
			if txErr = s.revokeUserAccessByOperatorTx(ctx, tx, userID, tenantID); txErr != nil {
				return txErr
			}
		}
		if txErr = q.EnqueueMediaAuthorityObligation(ctx, commodoredb.EnqueueMediaAuthorityObligationParams{
			Lane: commodoredb.MediaAuthorityLaneIngestRevocation, TargetKey: commodoredb.TenantMediaAuthorityTarget(tenantID).Key,
			TargetKind: commodoredb.MediaAuthorityTargetTenant, TenantID: tenantID, Reason: sharedauthority.ReasonAccountInactive,
			SourceService: "commodore", SourceEventID: "tenant-suspended-stop:" + tenantID,
		}); txErr != nil {
			return txErr
		}
		if txErr = enqueueTenantAccessRefreshTx(ctx, q, tenantID, "tenant_suspended"); txErr != nil {
			return txErr
		}
		response = &commodorepb.AdminTenantSuspensionResponse{TenantId: tenantID, Suspended: true, SuspendedAt: timestamppb.New(suspendedAt.Time), SuspendedBy: actor, Changed: true}
		if txErr = q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{TenantID: tenantID, ActorUserID: actor, TargetID: tenantID, Action: "tenant_suspended", Reason: reason}); txErr != nil {
			return txErr
		}
		return s.enqueueOperatorActionTx(ctx, tx, "tenant", tenantID, &ipcpb.OperatorActionEvent{Action: "tenant_suspended", TenantId: tenantID})
	})
	s.tenantSuspensions.invalidate(tenantID)
	if err != nil {
		return nil, tenantSuspensionError("suspend tenant", err)
	}
	response.QuartermasterConfirmed = s.deliverTenantSuspensionNow(ctx, tenantID)
	return response, nil
}

// AdminUnsuspendTenant ends a suspension. Access returns to each user's own
// state and a new sign-in is required. A session stop that is being delivered
// refuses the call, because it could still reach a cell after the tenant is
// restored; one that is only queued is withdrawn. Only platform-operator JWTs
// may call it.
func (s *CommodoreServer) AdminUnsuspendTenant(ctx context.Context, req *commodorepb.AdminUnsuspendTenantRequest) (*commodorepb.AdminTenantSuspensionResponse, error) {
	tenantID, reason, err := tenantSuspensionInput(ctx, req.GetTenantId(), req.GetReason())
	if err != nil {
		return nil, err
	}
	var response *commodorepb.AdminTenantSuspensionResponse
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		response = &commodorepb.AdminTenantSuspensionResponse{TenantId: tenantID}
		q := commodoredb.New(tx)
		access, txErr := q.LockTenantAccountAccess(ctx, tenantID)
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "tenant has no account state")
		}
		if txErr != nil {
			return txErr
		}
		if access.ClosedAt.Valid {
			return status.Error(codes.FailedPrecondition, "tenant account is permanently closed")
		}
		if !access.SuspendedAt.Valid {
			return nil
		}
		stopKey := commodoredb.TenantMediaAuthorityTarget(tenantID).Key
		delivering, txErr := q.LockTenantIngestStop(ctx, commodoredb.LockTenantIngestStopParams{TenantID: tenantID, TargetKey: stopKey})
		if txErr != nil && !errors.Is(txErr, sql.ErrNoRows) {
			return txErr
		}
		if delivering {
			return status.Error(codes.Aborted, "the tenant's session stop is being delivered; retry in a minute")
		}
		if txErr = q.WithdrawTenantIngestStop(ctx, commodoredb.WithdrawTenantIngestStopParams{TenantID: tenantID, TargetKey: stopKey}); txErr != nil {
			return txErr
		}
		if txErr = q.UnsuspendTenantAccount(ctx, tenantID); txErr != nil {
			return txErr
		}
		if txErr = enqueueTenantAccessRefreshTx(ctx, q, tenantID, "tenant_unsuspended"); txErr != nil {
			return txErr
		}
		response.Changed = true
		if txErr = q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{TenantID: tenantID, ActorUserID: middleware.GetUserID(ctx), TargetID: tenantID, Action: "tenant_unsuspended", Reason: reason}); txErr != nil {
			return txErr
		}
		return s.enqueueOperatorActionTx(ctx, tx, "tenant", tenantID, &ipcpb.OperatorActionEvent{Action: "tenant_unsuspended", TenantId: tenantID})
	})
	s.tenantSuspensions.invalidate(tenantID)
	if err != nil {
		return nil, tenantSuspensionError("unsuspend tenant", err)
	}
	response.QuartermasterConfirmed = s.deliverTenantSuspensionNow(ctx, tenantID)
	return response, nil
}

// enqueueTenantAccessRefreshTx refreshes the tenant's authority and, without
// depending on that compile, every object authority a cell still holds. The
// objects carry their own refusal while the tenant is suspended, so restoring
// the tenant alone would leave them refused.
func enqueueTenantAccessRefreshTx(ctx context.Context, q *commodoredb.Queries, tenantID, reason string) error {
	source := reason + ":" + tenantID
	if err := q.EnqueueMediaAuthorityEvent(ctx, commodoredb.TenantMediaAuthorityTarget(tenantID), tenantID, reason, "commodore", source); err != nil {
		return err
	}
	return q.EnqueueMediaAuthorityEvent(ctx, commodoredb.TenantMediaObjectsAuthorityTarget(tenantID), tenantID, "tenant_media_objects:"+reason, "commodore", source)
}

func tenantSuspensionError(action string, err error) error {
	if status.Code(err) != codes.Unknown {
		return err
	}
	return status.Errorf(codes.Internal, "%s: %v", action, err)
}

// AdminListTenantUsers lists a tenant's users with their full wallet addresses
// and no credentials. Only platform-operator JWTs may call it.
func (s *CommodoreServer) AdminListTenantUsers(ctx context.Context, req *commodorepb.AdminListTenantUsersRequest) (*commodorepb.AdminListTenantUsersResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	limit := req.GetLimit()
	if limit == 0 {
		limit = tenantUserPageDefault
	}
	if limit < 1 || limit > tenantUserPageMax {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("limit must be 1..%d", tenantUserPageMax))
	}
	after := strings.TrimSpace(req.GetAfterUserId())
	if after != "" {
		afterID, parseErr := uuid.Parse(after)
		if parseErr != nil {
			return nil, status.Error(codes.InvalidArgument, "after_user_id must be a UUID")
		}
		after = afterID.String()
	}
	tenantID := tenant.String()
	queries := commodoredb.New(s.db)
	users, err := queries.ListTenantAccountUserPage(ctx, commodoredb.ListTenantAccountUserPageParams{TenantID: tenantID, AfterID: after, RowLimit: limit + 1})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list tenant users: %v", err)
	}
	out := &commodorepb.AdminListTenantUsersResponse{TenantId: tenantID, HasMore: len(users) > int(limit)}
	if out.HasMore {
		users = users[:limit]
	}
	if len(users) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(users))
	entries := make(map[string]*commodorepb.TenantUserEntry, len(users))
	for _, user := range users {
		entry := &commodorepb.TenantUserEntry{UserId: user.ID, Email: user.Email, Role: user.Role, IsActive: user.IsActive, Verified: user.Verified, PlatformOperator: user.IsPlatformOperator,
			CreatedAt: optionalTimestamp(user.CreatedAt), LastLoginAt: optionalTimestamp(user.LastLoginAt), CanonicalEmail: user.CanonicalEmail}
		ids, entries[user.ID] = append(ids, user.ID), entry
		out.Users = append(out.Users, entry)
	}
	wallets, err := queries.ListWalletsForTenantUsers(ctx, commodoredb.ListWalletsForTenantUsersParams{TenantID: tenantID, UserIds: ids})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list tenant wallets: %v", err)
	}
	for _, wallet := range wallets {
		if entry := entries[wallet.UserID]; entry != nil {
			entry.Wallets = append(entry.Wallets, &commodorepb.TenantUserWallet{ChainType: wallet.ChainType, Address: wallet.WalletAddress,
				CreatedAt: optionalTimestamp(wallet.CreatedAt), LastAuthAt: optionalTimestamp(wallet.LastAuthAt)})
		}
	}
	return out, nil
}

// refuseSuspendedDelegation refuses every call made with a delegated API-token
// or wallet assertion of a suspended tenant. Authentication already checks an
// interactive session's tenant (ValidateSession) but verifies an assertion
// from its signature alone. Service calls act for no tenant credential, so
// each service method that grants access checks the tenant itself. The state
// comes from tenantSuspensions: no change notice reaches every Commodore
// replica, so a suspension reaches a replica that did not run it within
// tenantSuspensionCacheTTL. A failed read refuses the call.
func (s *CommodoreServer) refuseSuspendedDelegation(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	switch ctxkeys.GetAuthType(ctx) {
	case "", "jwt", "service":
		return handler(ctx, req)
	}
	tenantID := strings.TrimSpace(ctxkeys.GetTenantID(ctx))
	if tenantID == "" {
		return handler(ctx, req)
	}
	suspended, err := s.tenantSuspensions.tenantSuspended(ctx, tenantID, commodoredb.New(s.db).IsTenantSuspended)
	if err != nil {
		return nil, failRequest(ctx, s.logger.WithField("tenant_id", tenantID), err,
			"Failed to read tenant suspension for a delegated call", status.Error(codes.Unavailable, "tenant state unavailable"))
	}
	if suspended {
		return nil, grpcutil.AccountSuspendedError()
	}
	return handler(ctx, req)
}

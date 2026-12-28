package grpc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"frameworks/api_control/internal/database/commodoredb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/middleware"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	protectedSystemTenant     = "system_tenant"
	protectedPlatformOperator = "active_platform_operator"
	// containmentSigningKeyLimit exceeds activeSigningKeyCap, so one read
	// returns every active key.
	containmentSigningKeyLimit = 100
)

// containmentProtection names why the tenant must not be contained, or "".
func (s *CommodoreServer) containmentProtection(ctx context.Context, q *commodoredb.Queries, tenantID string) (string, error) {
	if tenantID == s.systemTenantID.String() {
		return protectedSystemTenant, nil
	}
	operators, err := q.CountActivePlatformOperators(ctx, tenantID)
	if err != nil {
		return "", err
	}
	if operators > 0 {
		return protectedPlatformOperator, nil
	}
	return "", nil
}

func (s *CommodoreServer) requireContainableTenant(ctx context.Context, q *commodoredb.Queries, tenantID string) error {
	protection, err := s.containmentProtection(ctx, q, tenantID)
	if err != nil {
		return err
	}
	if protection != "" {
		return status.Errorf(codes.FailedPrecondition, "the tenant cannot be contained: %s", protection)
	}
	return nil
}

func containmentTargetInput(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (tenantID, targetID, reason string, err error) {
	if tenantID, reason, err = tenantSuspensionInput(ctx, req.GetTenantId(), req.GetReason()); err != nil {
		return "", "", "", err
	}
	target, parseErr := uuid.Parse(strings.TrimSpace(req.GetTargetId()))
	if parseErr != nil {
		return "", "", "", status.Error(codes.InvalidArgument, "target_id must be a UUID")
	}
	return tenantID, target.String(), reason, nil
}

func recordContainment(ctx context.Context, q *commodoredb.Queries, tenantID, targetID, action, reason string) error {
	return q.RecordOperatorAccountAudit(ctx, commodoredb.RecordOperatorAccountAuditParams{
		TenantID: tenantID, ActorUserID: middleware.GetUserID(ctx), TargetID: targetID, Action: action, Reason: reason,
	})
}

// AdminGetTenantContainment reads which account credentials of the tenant still
// work. The API tokens, streams and push targets have their own paged reads.
func (s *CommodoreServer) AdminGetTenantContainment(ctx context.Context, req *commodorepb.AdminGetTenantContainmentRequest) (*commodorepb.AdminGetTenantContainmentResponse, error) {
	if err := middleware.RequirePlatformOperatorJWT(ctx); err != nil {
		return nil, err
	}
	tenant, err := uuid.Parse(strings.TrimSpace(req.GetTenantId()))
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "tenant_id must be a UUID")
	}
	tenantID, q := tenant.String(), commodoredb.New(s.dbFor(ctx))
	fail := func(what string, err error) (*commodorepb.AdminGetTenantContainmentResponse, error) {
		return nil, status.Errorf(codes.Internal, "read tenant %s: %v", what, err)
	}
	out := &commodorepb.AdminGetTenantContainmentResponse{TenantId: tenantID}
	if out.HasAccount, err = q.TenantHasLocalAccount(ctx, tenantID); err != nil {
		return fail("account", err)
	}
	if out.ProtectedReason, err = s.containmentProtection(ctx, q, tenantID); err != nil {
		return fail("platform operators", err)
	}
	refusal, err := q.GetTenantAccountRefusal(ctx, tenantID)
	if err != nil {
		return fail("account state", err)
	}
	out.Suspended, out.Closed = refusal.Suspended, refusal.Closed
	live, err := q.CountTenantLiveSessions(ctx, tenantID)
	if err != nil {
		return fail("sessions", err)
	}
	out.LiveSessions, out.LiveRefreshTokens = live.Sessions, live.RefreshTokens
	keys, err := q.ListSigningKeysByStatus(ctx, commodoredb.ListSigningKeysByStatusParams{TenantID: tenantID, Status: "active", RowLimit: containmentSigningKeyLimit})
	if err != nil {
		return fail("signing keys", err)
	}
	for _, key := range keys {
		out.ActiveSigningKeys = append(out.ActiveSigningKeys, &commodorepb.TenantSigningKeyEntry{
			Id: key.ID, Kid: key.Kid, Name: key.Name, CreatedAt: optionalTimestamp(key.CreatedAt), LastUsedAt: optionalTimestamp(key.LastUsedAt),
		})
	}
	if out.PendingKeyInvalidations, err = q.CountPendingKeyInvalidations(ctx, tenantID); err != nil {
		return fail("signing-key invalidations", err)
	}
	return out, nil
}

// AdminListTenantEnabledPushTargets pages the push targets a live stream of the
// tenant would restream to, with no path, stream key or credential.
func (s *CommodoreServer) AdminListTenantEnabledPushTargets(ctx context.Context, req *commodorepb.AdminListTenantEnabledPushTargetsRequest) (*commodorepb.AdminListTenantEnabledPushTargetsResponse, error) {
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
	after := strings.TrimSpace(req.GetAfterId())
	if after != "" {
		afterID, parseErr := uuid.Parse(after)
		if parseErr != nil {
			return nil, status.Error(codes.InvalidArgument, "after_id must be a UUID")
		}
		after = afterID.String()
	}
	rows, err := commodoredb.New(s.dbFor(ctx)).ListTenantEnabledPushTargetPage(ctx, commodoredb.ListTenantEnabledPushTargetPageParams{TenantID: tenant.String(), AfterID: after, RowLimit: limit + 1})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list push targets: %v", err)
	}
	out := &commodorepb.AdminListTenantEnabledPushTargetsResponse{TenantId: tenant.String(), HasMore: len(rows) > int(limit)}
	if out.HasMore {
		rows = rows[:limit]
	}
	for _, row := range rows {
		endpoint := &commodorepb.TenantEndpoint{
			Kind: "push_target", Id: row.ID, StreamId: row.StreamID, Enabled: true, Status: row.Status, Platform: row.Platform,
			CreatedAt: optionalTimestamp(row.CreatedAt), LastUsedAt: optionalTimestamp(row.LastPushedAt),
		}
		s.fillEndpointURL(endpoint, "push_target_uri", row.TargetUri, s.fieldEncryptor)
		out.PushTargets = append(out.PushTargets, endpoint)
	}
	return out, nil
}

// AdminRevokeTenantSessions revokes the sessions and refresh tokens of every
// user of the tenant. It revokes even when none is live, so an access token
// issued just before the call is refused too.
func (s *CommodoreServer) AdminRevokeTenantSessions(ctx context.Context, req *commodorepb.AdminRevokeTenantSessionsRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	tenantID, reason, err := tenantSuspensionInput(ctx, req.GetTenantId(), req.GetReason())
	if err != nil {
		return nil, err
	}
	changed := false
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		if txErr := s.requireContainableTenant(ctx, q, tenantID); txErr != nil {
			return txErr
		}
		users, txErr := q.ListTenantAccountUsers(ctx, tenantID)
		if txErr != nil {
			return txErr
		}
		if changed = len(users) > 0; !changed {
			return nil
		}
		for _, userID := range users {
			if txErr = s.revokeUserAccessByOperatorTx(ctx, tx, userID, tenantID); txErr != nil {
				return txErr
			}
		}
		return recordContainment(ctx, q, tenantID, tenantID, "tenant_sessions_revoked", reason)
	})
	if err != nil {
		return nil, tenantSuspensionError("revoke tenant sessions", err)
	}
	return &commodorepb.AdminTenantContainmentResult{TenantId: tenantID, TargetId: tenantID, Changed: changed}, nil
}

// AdminRevokeTenantAPIToken revokes one API token of the tenant. Its events
// close the connections opened with the token.
func (s *CommodoreServer) AdminRevokeTenantAPIToken(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	tenantID, tokenID, reason, err := containmentTargetInput(ctx, req)
	if err != nil {
		return nil, err
	}
	changed := false
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		if txErr := s.requireContainableTenant(ctx, q, tenantID); txErr != nil {
			return txErr
		}
		revoked, txErr := s.revokeAPITokenTx(ctx, tx, commodoredb.RevokeAPITokenParams{
			TokenID: tokenID, UserID: middleware.GetUserID(ctx), TenantID: tenantID, TenantManager: true,
		})
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "API token not found in tenant")
		}
		if txErr != nil {
			return txErr
		}
		if changed = revoked.WasActive.Bool; !changed {
			return nil
		}
		return recordContainment(ctx, q, tenantID, tokenID, "api_token_revoked", reason)
	})
	if err != nil {
		return nil, tenantSuspensionError("revoke API token", err)
	}
	return &commodorepb.AdminTenantContainmentResult{TenantId: tenantID, TargetId: tokenID, Changed: changed}, nil
}

// AdminRevokeTenantSigningKey revokes one playback signing key of the tenant
// and queues its invalidation, which the outbox worker retries until every cell
// confirms it.
func (s *CommodoreServer) AdminRevokeTenantSigningKey(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	tenantID, keyID, reason, err := containmentTargetInput(ctx, req)
	if err != nil {
		return nil, err
	}
	q := commodoredb.New(s.dbFor(ctx))
	if err = s.requireContainableTenant(ctx, q, tenantID); err != nil {
		return nil, tenantSuspensionError("revoke signing key", err)
	}
	_, err = s.revokeSigningKey(ctx, keyID, tenantID, middleware.GetUserID(ctx), func(tx *sql.Tx) error {
		return recordContainment(ctx, commodoredb.New(tx), tenantID, keyID, "signing_key_revoked", reason)
	})
	changed := err == nil
	if errors.Is(err, errSigningKeyNotActive) {
		if _, err = q.GetSigningKey(ctx, commodoredb.GetSigningKeyParams{ID: keyID, TenantID: tenantID}); errors.Is(err, sql.ErrNoRows) {
			return nil, status.Error(codes.NotFound, "signing key not found in tenant")
		}
	}
	if err != nil {
		return nil, tenantSuspensionError("revoke signing key", err)
	}
	return &commodorepb.AdminTenantContainmentResult{TenantId: tenantID, TargetId: keyID, Changed: changed}, nil
}

// AdminDisableTenantPushTarget disables one push target of the tenant and keeps
// its configuration.
func (s *CommodoreServer) AdminDisableTenantPushTarget(ctx context.Context, req *commodorepb.AdminTenantContainmentRequest) (*commodorepb.AdminTenantContainmentResult, error) {
	tenantID, targetID, reason, err := containmentTargetInput(ctx, req)
	if err != nil {
		return nil, err
	}
	changed := false
	err = s.withEventTx(ctx, func(tx *sql.Tx) error {
		q := commodoredb.New(tx)
		if txErr := s.requireContainableTenant(ctx, q, tenantID); txErr != nil {
			return txErr
		}
		enabled, txErr := q.LockTenantPushTargetEnabled(ctx, commodoredb.LockTenantPushTargetEnabledParams{ID: targetID, TenantID: tenantID})
		if errors.Is(txErr, sql.ErrNoRows) {
			return status.Error(codes.NotFound, "push target not found in tenant")
		}
		if txErr != nil {
			return txErr
		}
		if changed = enabled; !changed {
			return nil
		}
		if _, txErr = s.updatePushTargetTx(ctx, tx, commodoredb.UpdatePushTargetFieldsParams{
			ID: targetID, TenantID: tenantID, UserID: middleware.GetUserID(ctx), TenantManager: true, ApplyEnabled: true, IsEnabled: false,
		}); txErr != nil {
			return txErr
		}
		return recordContainment(ctx, q, tenantID, targetID, "push_target_disabled", reason)
	})
	if err != nil {
		return nil, tenantSuspensionError("disable push target", err)
	}
	return &commodorepb.AdminTenantContainmentResult{TenantId: tenantID, TargetId: targetID, Changed: changed}, nil
}
